"""Persistent ownership of a dedicated agent Docker engine and runner installation."""

from __future__ import annotations

import fcntl
import json
import os
import uuid
from contextlib import contextmanager
from pathlib import Path

from . import docker_engine

_active_id: str | None = None
_INSTALLATION_LABEL = "logos.agent.worker-installation"
_ENGINE_OWNER = "logos_agent_worker_engine_owner"


def identity_dir() -> Path:
    return Path(os.getenv("LOGOS_AGENT_IDENTITY_DIR", "/var/lib/logos-agent/identity"))


def installation_id() -> str:
    """The ID also used by the read-only model and egress sidecars."""
    data = json.loads((identity_dir() / ".worker-identity.json").read_text())
    return str(uuid.UUID(data["installation_id"]))


def active() -> bool:
    return _active_id is not None


def container_labels() -> dict[str, str]:
    return {_INSTALLATION_LABEL: _active_id} if _active_id else {}


def mark_agent_creation(directory: Path) -> None:
    """Persist the create intent before handing any work to Docker."""
    with (directory / "agent-create-intent").open("x") as intent:
        os.fsync(intent.fileno())
    # Sync both entries in case this also was the first use of the session directory.
    for parent in (directory, directory.parent):
        fd = os.open(parent, os.O_RDONLY | os.O_DIRECTORY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)


@contextmanager
def identity_lock(core_url: str, worker_id: str):
    """Hold until all execution tasks have stopped, including on supervisor restart."""
    global _active_id
    root = identity_dir()
    root.mkdir(exist_ok=True, parents=True)
    identity = root / ".worker-identity.json"
    with (root / ".runner.lock").open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as exc:
            raise RuntimeError("another runner is using this worker's identity volume") from exc
        binding = {"core_url": core_url.rstrip("/"), "worker_id": worker_id}
        if identity.exists():
            saved = json.loads(identity.read_text())
            if any(saved.get(key) != value for key, value in binding.items()):
                raise RuntimeError("worker identity volume belongs to a different Core URL or worker")
        else:
            # Publication is atomic; sidecars must never observe a partially written ID.
            temporary = identity.with_suffix(".tmp")
            with temporary.open("w") as stream:
                json.dump({**binding, "installation_id": str(uuid.uuid4())}, stream)
                stream.flush()
                os.fsync(stream.fileno())
            temporary.chmod(0o644)
            temporary.replace(identity)
        _active_id = installation_id()
        try:
            yield _active_id
        finally:
            _active_id = None


async def bind_engine() -> None:
    """Reserve this engine for the one installed worker before reconciling jobs."""
    if not active():
        return
    await docker_engine.ensure_volume(_ENGINE_OWNER, labels=container_labels())
    owner = await docker_engine.inspect_volume(_ENGINE_OWNER)
    if (owner.get("Labels") or {}).get(_INSTALLATION_LABEL) != _active_id:
        raise RuntimeError("this Docker engine belongs to another agent worker installation")
    # Persist the daemon identity on the worker, too. A copied/restored identity
    # volume cannot silently adopt a different engine and replay its jobs.
    daemon_id = (await docker_engine._request("GET", "/info")).json().get("ID")
    if not daemon_id:
        raise RuntimeError("the worker Docker engine did not provide its ID")
    path = identity_dir() / ".docker-engine"
    if path.exists():
        if path.read_text() != daemon_id:
            raise RuntimeError("the worker identity is bound to another Docker engine")
    else:
        temp = path.with_suffix(".tmp")
        temp.write_text(daemon_id)
        temp.replace(path)
