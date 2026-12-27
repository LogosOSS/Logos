"""A minimal async client for the Docker Engine API over its Unix socket.

Only the calls this service needs are implemented. Talking to the socket
directly rather than through the docker SDK keeps the dependency set small and
makes the security-relevant fields of a container creation explicit and
reviewable in one place — see :func:`create_session_container`, which is where
the isolation of an agent session is actually decided.
"""

from __future__ import annotations

import asyncio
import json
import re
import struct
from typing import Any, AsyncIterator

import httpx

from . import worker_runtime
from .config import settings

# The Engine API is versioned; pin low enough to work with older daemons but
# high enough for the fields used here (PidsLimit, NanoCPUs, ReadonlyRootfs).
# Docker Engine 26 supports the verifier's volume subpaths. Using the same
# API for all operations also works on engines that have retired API 1.43.
_BASE = "http://docker/v1.45"  # NOSONAR - local Docker Unix socket
VERIFIER_SLOT_PATTERN = re.compile(r"verifier-[0-9a-f]{32}")


class DockerError(RuntimeError):
    def __init__(self, status: int, message: str) -> None:
        super().__init__(f"docker api {status}: {message}")
        self.status = status
        self.message = message


def _client(timeout: float = 30.0) -> httpx.AsyncClient:
    transport = httpx.AsyncHTTPTransport(uds=settings.docker_socket)
    return httpx.AsyncClient(transport=transport, base_url=_BASE, timeout=timeout)


async def _request(method: str, path: str, **kwargs: Any) -> httpx.Response:
    async with _client() as client:
        response = await client.request(method, path, **kwargs)
    if response.status_code >= 400:
        try:
            message = response.json().get("message", response.text)
        except Exception:
            message = response.text
        raise DockerError(response.status_code, message)
    return response


def _memory_bytes(memory_mb: int | None) -> int:
    """The memory limit of a session's container: the session's own, or the configured default."""
    return (memory_mb if memory_mb else settings.session_memory_mb) * 1024 * 1024


async def ping() -> bool:
    try:
        await _request("GET", "/_ping")
        return True
    except Exception:
        return False


async def ensure_volume(name: str, labels: dict[str, str] | None = None) -> None:
    """Create a named volume if it does not exist. Idempotent."""
    try:
        await _request("GET", f"/volumes/{name}")
        return
    except DockerError as exc:
        if exc.status != 404:
            raise
    await _request(
        "POST",
        "/volumes/create",
        json={"Name": name, "Labels": labels or {}},
    )


async def inspect_volume(name: str) -> dict[str, Any]:
    return (await _request("GET", f"/volumes/{name}")).json()


async def volume_mountpoint(name: str) -> str:
    """The host path of a named volume (local driver only).

    Named volumes can only be mounted whole into a container, so binding a
    session to just its own subdirectory goes through the volume's host
    path: the daemon resolves the bind on the host, where the subdirectory
    exists (the service creates it through its own mount of the same volume).

    `GET /volumes/{name}` returns the volume object itself — `Mountpoint` is
    a top-level field, not nested under the volume's name.
    """
    info = await inspect_volume(name)
    mountpoint = info.get("Mountpoint")
    if not mountpoint:
        raise DockerError(500, f"volume {name} has no host mountpoint (driver: {info.get('Driver')})")
    return mountpoint


async def volume_usage_bytes() -> dict[str, int | None]:
    """Return Docker's logical volume sizes, with unknown entries kept as None."""
    response = await _request("GET", "/system/df", params={"type": "volume"})
    payload = response.json()
    rows = payload.get("Volumes") if isinstance(payload, dict) else None
    if not isinstance(rows, list):
        return {}
    sizes: dict[str, int | None] = {}
    for row in rows:
        if not isinstance(row, dict) or not isinstance(row.get("Name"), str):
            continue
        data = row.get("UsageData")
        size = data.get("Size") if isinstance(data, dict) else None
        sizes[row["Name"]] = size if type(size) is int and size >= 0 else None
    return sizes


async def remove_volume(name: str, *, force: bool = False) -> None:
    try:
        await _request("DELETE", f"/volumes/{name}", params={"force": str(force).lower()})
    except DockerError as exc:
        if exc.status != 404:
            raise


async def containers_using_volume(name: str) -> list[dict[str, Any]]:
    """Every container that mounts the volume, in any state."""
    filters = json.dumps({"volume": [name]})
    return (await _request("GET", "/containers/json", params={"all": "true", "filters": filters})).json()


async def ensure_network(name: str, *, internal: bool = False) -> None:
    """Create a network if it does not exist, and verify what is there.

    For the session network ``internal`` *is* the isolation boundary: an
    internal bridge has no route out of the host, which is the only reason a
    container running an agent with permission prompts disabled may hold no
    reusable credential and still be safe. So an existing network is not
    taken on trust — one created as a plain bridge by an older deployment,
    or by hand, would silently give every session external egress. A
    mismatch raises rather than being corrected, because rewriting a live
    network would disconnect whatever is attached to it; the fix is an
    operator removing it while nothing runs.
    """
    try:
        response = await _request("GET", f"/networks/{name}")
    except DockerError as exc:
        if exc.status != 404:
            raise
    else:
        actual = bool(response.json().get("Internal", False))
        if actual != internal:
            raise DockerError(
                409,
                f"network '{name}' exists with Internal={actual}, but this runner "
                f"requires Internal={internal}. Sessions on a non-internal session "
                f"network would have external egress. Remove the network while no "
                f"session is running and let the runner recreate it.",
            )
        return
    await _request(
        "POST",
        "/networks/create",
        json={
            "Name": name,
            "Driver": "bridge",
            "Internal": internal,
            "Labels": {"logos.agent": "session-network"},
        },
    )


async def image_present(image: str) -> bool:
    """Whether an image is on this host already.

    Sessions run an image the registry publishes on every build of the
    default branch. Between a merge and that build finishing — or when a
    deployment has never pulled it — the first session dies with a bare
    `404: No such image`, which reads like a bug in the runner rather than
    a missing artefact. Asking first turns that into a sentence.
    """
    try:
        await _request("GET", f"/images/{image}/json")
        return True
    except DockerError as exc:
        if exc.status == 404:
            return False
        raise


async def create_session_container(
    *,
    name: str,
    image: str,
    env: dict[str, str],
    workspace_volume: str,
    artifact_host_path: str,
    state_host_path: str | None = None,
    ssh_known_hosts_host_path: str | None = None,
    ssh_key_host_path: str | None = None,
    session_id: int,
    labels: dict[str, str] | None = None,
    network: str | None = None,
    cache_volume: str | None = None,
    memory_mb: int | None = None,
    verification_scratch: tuple[str, str, str] | None = None,
) -> str:
    """Create the container an agent session runs in.

    This is the isolation boundary, so the restrictions are set here rather
    than left to the image:

    * no Docker socket — a session can never reach the daemon that runs it,
      which is what stops it escaping into the rest of the stack;
    * all capabilities dropped and privilege escalation disabled;
    * memory, CPU, and PID ceilings, so one runaway session cannot take the
      host down or eat the capacity this runner exists to reclaim;
    * only two writable mounts, the workspace volume and this session's own
      artefact directory (a host path, so the bind cannot grow to the shared
      volume and expose other sessions' output); everything else is
      read-only.

    ``state_host_path``, when given, adds a third mount that is
    deliberately *not* writable: the runner's own state for this session
    (the pause mark) at ``/logos/state``, read-only. The enforcement is the
    ``:ro`` flag itself — the container runs with every capability dropped
    and no privilege escalation, so the agent cannot remount it — which is
    what keeps the mark out of reach even though the artefact directory
    next door is the agent's to write. The helper phases pass nothing, so a
    container that never reads the mark also never mounts it.

    The SSH trust helper mounts only the persistent host-key file writable
    and an optional deploy key read-only. Other helpers only read those
    files; the agent phase receives neither.

    The default network is the internal session network (the agent phase);
    the trusted helper containers pass the egress network explicitly.
    """
    verifying = env.get("LOGOS_SESSION_PHASE") == "verify"
    if verification_scratch is not None and not verifying:
        raise ValueError("only a verifier may mount verification scratch")
    if verifying and (ssh_key_host_path or ssh_known_hosts_host_path or state_host_path):
        raise ValueError("verification cannot mount credentials or runner state")
    if verifying and any(key in env for key in ("GITHUB_TOKEN", "GH_TOKEN", "GIT_SSH_COMMAND", "ANTHROPIC_AUTH_TOKEN")):
        raise ValueError("verification cannot receive credentials")
    if verifying and verification_scratch is None:
        raise ValueError("verification requires a private disk scratch reservation")
    mount_mode = ":ro" if verifying else ""
    binds = [
        f"{workspace_volume}:/workspace{mount_mode}",
        f"{artifact_host_path}:/artifacts{mount_mode}",
    ]
    if state_host_path:
        binds.append(f"{state_host_path}:/logos/state:ro")
    if cache_volume:
        # Toolchains and downloads that outlive one session of a workspace.
        # Only the agent phase writes it; verification reads it. The trusted
        # helpers never mount it, so nothing a session put there runs where
        # a credential is.
        if env.get("LOGOS_SESSION_PHASE") not in {"agent", "verify"}:
            raise ValueError("only the agent and verification phases may mount the workspace cache")
        binds.append(f"{cache_volume}:/cache{mount_mode}")
    trust_only = env.get("LOGOS_SESSION_PHASE") == "ssh-trust"
    if trust_only:
        # Host-key learning cannot see any session-writable files, including
        # repository metadata, home configuration, and artefacts.
        binds = []
        if not ssh_known_hosts_host_path:
            raise ValueError("SSH trust helper requires persistent known_hosts")
    if ssh_known_hosts_host_path:
        mode = "rw" if trust_only else "ro"
        binds.append(f"{ssh_known_hosts_host_path}:/logos/ssh_known_hosts:{mode}")
    if ssh_key_host_path:
        binds.append(f"{ssh_key_host_path}:/logos/deploy_key:ro")
    host_config: dict[str, Any] = {
        "Binds": binds,
        "NetworkMode": "none" if verifying else network or settings.session_network,
        "ReadonlyRootfs": True,
        "CapDrop": ["ALL"],
        "SecurityOpt": ["no-new-privileges:true"],
        "Memory": _memory_bytes(memory_mb),
        "MemorySwap": _memory_bytes(memory_mb),  # no swap: OOM instead of thrash
        "NanoCpus": int(settings.session_cpus * 1_000_000_000),
        "PidsLimit": settings.session_pids_limit,
        "AutoRemove": False,  # keep exit status readable after the run
        "RestartPolicy": {"Name": "no"},
    }

    if not verifying:
        # Keep the ordinary agent and trusted helpers' isolated temporary
        # storage. The verifier only gets a private disk mount.
        host_config["Tmpfs"] = {
            "/tmp": "rw,exec,nosuid,size=2g",  # NOSONAR - a private tmpfs inside the container, not a host directory
            "/home/agent/.cache": "rw,nosuid,size=2g",
        }

    if verification_scratch is not None:
        scratch_volume, scratch_slot, marker = verification_scratch
        if not VERIFIER_SLOT_PATTERN.fullmatch(scratch_slot):
            raise ValueError("verification scratch requires a private slot name")
        # Docker mounts only this pre-existing subdirectory, not the whole
        # volume. Do not bind-mount paths under the daemon's data root.
        # Docker writes stdout/stderr outside the scratch filesystem. Keep
        # diagnostics without letting build output fill that other disk.
        host_config["LogConfig"] = {"Type": "local", "Config": {"max-size": "10m", "max-file": "2"}}
        # A hard per-file limit complements (but cannot replace) the host
        # pressure guard: multiple files still consume the same filesystem.
        file_limit = 8 * 1024**3
        host_config["Ulimits"] = [{"Name": "fsize", "Soft": file_limit, "Hard": file_limit}]
        host_config["Mounts"] = [
            {
                "Type": "volume",
                "Source": scratch_volume,
                "Target": "/logos-verifier-scratch",
                "ReadOnly": False,
                "VolumeOptions": {"Subpath": scratch_slot, "NoCopy": True},
            }
        ]
        env = {**env, "LOGOS_VERIFICATION_SCRATCH_MARKER": marker, "TMPDIR": "/logos-verifier-scratch"}

    payload: dict[str, Any] = {
        "Image": image,
        "Env": [f"{k}={v}" for k, v in env.items()],
        "Labels": {
            "logos.agent.session": str(session_id),
            "logos.agent.managed": "true",
            **(labels or {}),
            **worker_runtime.container_labels(),
        },
        "WorkingDir": "/tmp" if trust_only else "/workspace",  # NOSONAR - the container's own private tmpfs
        "HostConfig": host_config,
        "Tty": False,
        "OpenStdin": False,
        # Never run as root inside the container; the image creates this user.
        "User": "agent",
    }
    if verifying:
        payload["Entrypoint"] = ["python3", "/usr/local/lib/verify_checkout.py"]

    response = await _request(
        "POST",
        "/containers/create",
        params={"name": name},
        json=payload,
    )
    return response.json()["Id"]


async def create_screenshot_container(
    *,
    name: str,
    image: str,
    url: str,
    output_path: str,
    artifact_host_path: str,
    session_id: int,
    memory_mb: int | None = None,
) -> str:
    """Create a one-shot container that renders one page to a PNG.

    Screenshots run *outside* the session against the Dev instance already running,
    so this is a small dedicated container rather than part of a session: it
    runs the same workspace image's browser tooling on the same isolation
    footing — no socket, no capabilities, read-only rootfs, capped resources —
    and gets exactly the session's own artefact directory to write into.
    """
    host_config: dict[str, Any] = {
        "Binds": [f"{artifact_host_path}:/artifacts"],
        # The page to photograph is on the dev environment, i.e. outside:
        # the screenshot runs on the egress network, not the internal
        # session network.
        "NetworkMode": settings.session_egress_network,
        "ReadonlyRootfs": True,
        "Tmpfs": {"/tmp": "rw,nosuid,size=2g"},  # NOSONAR - a private tmpfs inside the container
        "CapDrop": ["ALL"],
        "SecurityOpt": ["no-new-privileges:true"],
        "Memory": _memory_bytes(memory_mb),
        "MemorySwap": _memory_bytes(memory_mb),
        "NanoCpus": int(settings.session_cpus * 1_000_000_000),
        "PidsLimit": settings.session_pids_limit,
        "AutoRemove": False,  # keep exit status readable
        "RestartPolicy": {"Name": "no"},
    }

    payload: dict[str, Any] = {
        "Image": image,
        # The image's entrypoint is the session harness; a screenshot has no
        # session, so run the page-capture script directly.
        "Entrypoint": ["node", "/usr/local/lib/screenshot.js"],
        "Cmd": [url, output_path],
        "Env": [
            # HOME lives on the read-only rootfs here; /tmp is the scratch
            # space Chromium and Node need.
            "HOME=/tmp",
            "PLAYWRIGHT_BROWSERS_PATH=/opt/playwright",
        ],
        "Labels": {
            "logos.agent.session": str(session_id),
            "logos.agent.screenshot": "true",
            **worker_runtime.container_labels(),
            "logos.agent.managed": "true",
        },
        "WorkingDir": "/tmp",  # NOSONAR - the container's own private tmpfs
        "HostConfig": host_config,
        "User": "agent",
        "Tty": False,
        "OpenStdin": False,
    }

    response = await _request("POST", "/containers/create", params={"name": name}, json=payload)
    return response.json()["Id"]


async def start_container(container_id: str) -> None:
    await _request("POST", f"/containers/{container_id}/start")


async def stop_container(container_id: str, *, timeout_s: int = 10) -> None:
    try:
        await _request(
            "POST",
            f"/containers/{container_id}/stop",
            params={"t": timeout_s},
            # Stopping waits for the grace period, so the HTTP timeout must
            # outlast it or the call raises while the daemon is still working.
        )
    except DockerError as exc:
        # 304 = already stopped, 404 = already gone. Both are the desired state.
        if exc.status not in (304, 404):
            raise


async def pause_container(container_id: str) -> bool:
    """Freeze a session so its CPU and GPU-adjacent work stops immediately.

    Pausing (SIGSTOP via the freezer cgroup) keeps the process tree and the
    workspace intact, which is what lets a paused session resume mid-task when
    load drops again.

    Returns whether the container is actually frozen now. Docker answers 409
    for a container that is not running and 404 for one that is gone: both
    mean there is nothing to freeze, and the caller must not record the
    session as paused on the strength of them — a row moved to 'paused'
    around an exited container can never be settled.
    """
    try:
        await _request("POST", f"/containers/{container_id}/pause")
    except DockerError as exc:
        if exc.status == 304:
            # Already paused: the desired state, just not by this call.
            return True
        if exc.status in (404, 409):
            return False
        raise
    return True


async def unpause_container(container_id: str) -> bool:
    """Thaw a paused session. Returns whether it is running again.

    304 means it was not frozen in the first place, which is the desired
    end state; 404 and 409 mean there is no running container to thaw, and
    the caller must not record the session as running again.

    Docker also answers 500 "Container … is not paused" for a container
    that is running — the same situation as 304, reported differently, and
    in production it escaped as an exception that killed the whole
    scheduler pass. A container that is already running is what the caller
    asked for.
    """
    try:
        await _request("POST", f"/containers/{container_id}/unpause")
    except DockerError as exc:
        if exc.status == 304 or (exc.status == 500 and "is not paused" in str(exc)):
            return True
        if exc.status in (404, 409):
            return False
        raise
    return True


async def disconnect_network(network: str, container_id: str) -> bool:
    """Detach a container from a network.

    Keeps a frozen session from reaching the model gateway, but it does not
    end the connections the session already has open: removing the
    interface sends the peer nothing, so the gateway keeps waiting on a
    client that will never read again. Ending the generation those
    connections started is the orchestrator's job (see
    ``upstream.cancel_client_requests``).

    Best effort: a container that is already detached, or gone, is the
    desired state.
    """
    try:
        await _request("POST", f"/networks/{network}/disconnect", json={"Container": container_id, "Force": True})
    except DockerError as exc:
        if exc.status in (403, 404):
            return False
        raise
    return True


async def connect_network(network: str, container_id: str) -> bool:
    """Attach a container to a network again. Idempotent."""
    try:
        await _request("POST", f"/networks/{network}/connect", json={"Container": container_id})
    except DockerError as exc:
        # 403 is Docker's answer for an endpoint that already exists on this
        # network — which is what the caller wanted.
        if exc.status == 403:
            return True
        if exc.status == 404:
            return False
        raise
    return True


async def remove_container(container_id: str, *, force: bool = True) -> None:
    try:
        await _request("DELETE", f"/containers/{container_id}", params={"force": str(force).lower()})
    except DockerError as exc:
        if exc.status != 404:
            raise


async def inspect_container(container_id: str) -> dict[str, Any] | None:
    try:
        response = await _request("GET", f"/containers/{container_id}/json")
    except DockerError as exc:
        if exc.status == 404:
            return None
        raise
    return response.json()


async def container_ip(container_id: str, network: str) -> str | None:
    """The container's address on ``network``, or ``None`` if it has none."""
    info = await inspect_container(container_id)
    networks = ((info or {}).get("NetworkSettings") or {}).get("Networks") or {}
    address = (networks.get(network) or {}).get("IPAddress")
    return address or None


async def container_state(container_id: str) -> tuple[str, int | None]:
    """Return (status, exit_code). Status is Docker's own vocabulary."""
    info = await inspect_container(container_id)
    if info is None:
        return "gone", None
    state = info.get("State", {})
    exit_code = state.get("ExitCode")
    return state.get("Status", "unknown"), exit_code


def _demux(chunk: bytes) -> AsyncIterator[str]:  # pragma: no cover - helper shape
    raise NotImplementedError


async def stream_logs(container_id: str, *, since: int = 0, follow: bool = True) -> AsyncIterator[str]:
    """Yield log lines from a container.

    Without a TTY the daemon multiplexes stdout and stderr into a framed
    stream: an 8-byte header per frame, where byte 0 is the stream index and
    bytes 4..8 are the payload length. Both streams are merged here — for an
    agent transcript the interleaving is the useful part.
    """
    params = {
        "stdout": "true",
        "stderr": "true",
        "follow": "true" if follow else "false",
        "since": str(since),
        "timestamps": "false",
    }
    transport = httpx.AsyncHTTPTransport(uds=settings.docker_socket)
    async with httpx.AsyncClient(transport=transport, base_url=_BASE, timeout=None) as client:
        async with client.stream("GET", f"/containers/{container_id}/logs", params=params) as response:
            if response.status_code >= 400:
                body = await response.aread()
                raise DockerError(response.status_code, body.decode("utf-8", "replace"))
            buffer = bytearray()
            async for chunk in response.aiter_bytes():
                buffer.extend(chunk)
                while len(buffer) >= 8:
                    header = bytes(buffer[:8])
                    # A plain (non-multiplexed) stream can appear when the
                    # container was created with a TTY. Detect it by an
                    # implausible stream index and fall back to raw decoding.
                    if header[0] not in (0, 1, 2):
                        text = bytes(buffer).decode("utf-8", "replace")
                        buffer.clear()
                        for line in text.splitlines():
                            yield line
                        break
                    (length,) = struct.unpack(">I", header[4:8])
                    if len(buffer) < 8 + length:
                        break
                    payload = bytes(buffer[8 : 8 + length])
                    del buffer[: 8 + length]
                    for line in payload.decode("utf-8", "replace").splitlines():
                        yield line


async def wait_container(container_id: str, timeout_s: int) -> int | None:
    """Wait for a container to exit; return its exit code, or None on timeout."""
    try:
        async with _client(timeout=timeout_s) as client:
            response = await client.post(f"/containers/{container_id}/wait")
        if response.status_code >= 400:
            raise DockerError(response.status_code, response.text)
        return int(response.json().get("StatusCode", -1))
    except (httpx.TimeoutException, asyncio.TimeoutError):
        return None


async def container_memory_usage(container_id: str) -> int | None:
    """Bytes charged to the Linux memory cgroup, including file cache."""
    response = await _request(
        "GET", f"/containers/{container_id}/stats", params={"stream": "false", "one-shot": "true"}, timeout=2
    )
    usage = (response.json().get("memory_stats") or {}).get("usage")
    return usage if type(usage) is int and usage >= 0 else None


async def list_managed_containers(*, all_states: bool = True) -> list[dict[str, Any]]:
    """Every container this service owns, including ones it has forgotten.

    Used on startup to reconcile: a restart of the runner must not orphan
    running sessions, and must not leave dead ones marked running.
    """
    labels = {"logos.agent.managed": "true", **worker_runtime.container_labels()}
    filters = json.dumps({"label": [f"{key}={value}" for key, value in labels.items()]})
    response = await _request("GET", "/containers/json", params={"all": str(all_states).lower(), "filters": filters})
    return response.json()
