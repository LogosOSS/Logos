"""Outbound-only entry point for the dedicated agent VM."""

from __future__ import annotations

import asyncio
import json
import logging
import os
import signal
import sys
import time
from pathlib import Path

import httpx

from . import (
    docker_engine,
    egress_grants,
    github,
    inference_settings,
    memory_budget,
    memory_usage,
    worker_client,
    worker_runtime,
    worker_store,
    workspace_storage,
)
from .artifacts import assessment_evidence, read_artifact
from .config import settings
from .sessions import artifact_dir, held_memory_mb, manager
from .worker_control import Heartbeat, Resources

logger = logging.getLogger(__name__)
_HEALTH = Path("/run/logos-agent-worker/heartbeat")
_INTERVAL = 5


async def _report(budget: memory_budget.Budget, ready: bool) -> dict:
    resources = Resources(
        max_parallel=settings.max_parallel_sessions,
        session_memory_mb=settings.session_memory_mb,
        budget_mb=budget.budget_mb,
        host_mb=budget.host_mb,
        cloud_relay=inference_settings.remote_transport_configured(),
        held_mb=held_memory_mb(),
        memory=memory_usage.snapshot(),
    )
    return await worker_client.post("heartbeat", Heartbeat(ready=ready, resources=resources).model_dump(mode="json"))


async def _execute(operation: str, arguments: dict) -> bytes:
    if operation == "storage":
        return (await workspace_storage.read(arguments["workspaces"])).model_dump_json().encode()
    sid = int(arguments["session_id"])
    if sid <= 0:
        raise ValueError("Invalid session ID")
    if operation == "cancel":
        return json.dumps(await manager.cancel(sid)).encode()
    if operation == "assessment":
        try:
            proof = await asyncio.to_thread(
                assessment_evidence, sid, arguments["kind"], arguments["checkout"], settings
            )
        except (OSError, KeyError, ValueError):
            return b'{"error":"Missing or invalid assessment evidence on the worker"}'
        return json.dumps(proof).encode()
    if operation == "messages":
        return await asyncio.to_thread(read_artifact, artifact_dir(sid), "messages.json", limit=512 * 1024)
    if operation == "screenshot":
        name = arguments["name"]
        if not name or name.startswith(".") or "/" in name or "\\" in name:
            raise ValueError("Invalid screenshot name")
        return await asyncio.to_thread(
            read_artifact, artifact_dir(sid), Path("screenshots") / name, limit=settings.screenshot_max_bytes
        )
    raise ValueError("Unknown operator request")


async def _reply(command: dict) -> None:
    try:
        try:
            content = await _execute(command["operation"], command["arguments"])
            code = 200
        except FileNotFoundError:
            content, code = b"", 404
        except Exception:
            logger.exception("Worker could not handle %s", command["operation"])
            content, code = b"", 503
        async with httpx.AsyncClient(verify=worker_client.ssl_context(), trust_env=False, timeout=30) as client:
            response = await client.post(
                worker_client.url(f"replies/{command['id']}"),
                params={"code": code},
                headers=worker_client.headers(),
                content=content,
            )
            if response.status_code != 404:
                response.raise_for_status()
    except Exception as exc:
        logger.warning("Worker operator reply failed (%s)", type(exc).__name__)


async def _cleanup_volumes() -> None:
    while True:
        try:
            for row in await worker_client.post("volumes/pending", {}):
                for key, prefix in (("volume_name", "logos_agent_ws_"), ("cache_name", "logos_agent_cache_")):
                    name = row[key]
                    if not name.startswith(prefix) or "/" in name:
                        raise ValueError("Invalid managed volume name")
                    await docker_engine.remove_volume(name)
                await worker_client.post(f"volumes/{int(row['id'])}/removed", {})
        except Exception as exc:
            logger.warning("Workspace cleanup deferred (%s)", type(exc).__name__)
        await asyncio.sleep(30)


async def _heartbeats(budget: memory_budget.Budget, ready: asyncio.Event) -> None:
    connected = False
    async with asyncio.TaskGroup() as replies:
        while True:
            try:
                healthy = (
                    ready.is_set()
                    and await docker_engine.ping()
                    and await docker_engine.image_present(settings.workspace_image)
                )
                result = await _report(budget, healthy)
                if healthy:
                    _HEALTH.touch()
                else:
                    _HEALTH.unlink(missing_ok=True)
                if not connected:
                    logger.info(
                        "Worker %s connected to %s at %s",
                        os.environ["LOGOS_AGENT_WORKER_ID"],
                        worker_client.core_url(),
                        result["last_contact"],
                    )
                connected = True
                for command in result["commands"]:
                    replies.create_task(_reply(command))
            except (OSError, ValueError, httpx.HTTPError, docker_engine.DockerError) as exc:
                if connected:
                    logger.warning(
                        "Worker %s lost contact at %s (%s)",
                        os.environ["LOGOS_AGENT_WORKER_ID"],
                        time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
                        type(exc).__name__,
                    )
                connected = False
            await asyncio.sleep(_INTERVAL)


async def run() -> None:
    stop = asyncio.Event()
    loop = asyncio.get_running_loop()
    for sig in (signal.SIGTERM, signal.SIGINT):
        loop.add_signal_handler(sig, stop.set)
    _HEALTH.unlink(missing_ok=True)
    with worker_runtime.identity_lock(worker_client.core_url(), os.environ["LOGOS_AGENT_WORKER_ID"]):
        async with worker_client.runner_connection() as reconcile:
            async with asyncio.TaskGroup() as tasks:
                service = tasks.create_task(_serve(stop))
                recovery = tasks.create_task(reconcile.wait())
                await asyncio.wait((service, recovery), return_when=asyncio.FIRST_COMPLETED)
                if reconcile.is_set():
                    service.cancel()
                recovery.cancel()
            if reconcile.is_set():
                raise RuntimeError("Core cannot confirm an expired write; restarting to reconcile assigned sessions")


async def _serve(stop: asyncio.Event) -> None:
    worker_store.install_client()
    if settings.pause_above_load <= settings.start_below_load:
        raise ValueError("The pause threshold must exceed the start threshold")
    if settings.session_github_token and settings.session_github_token == settings.github_token:
        logger.warning(
            "session containers get the runner's own GitHub token: it can dispatch "
            "workflows and edit workflow files. Issue a second token of the same "
            "account without 'workflow' scope as LOGOS_AGENT_SESSION_GITHUB_TOKEN to "
            "keep that out of the agent's reach."
        )
    for note in await github.verify_identities():
        logger.info("GitHub identity: %s", note)
    budget = await memory_budget.establish()
    if not budget:
        raise RuntimeError("The worker requires a known Docker memory budget")
    while not stop.is_set():
        try:
            await _report(budget, False)
            break
        except (OSError, ValueError, httpx.HTTPError) as exc:
            logger.warning("Worker registration failed: %s", exc)
            try:
                await asyncio.wait_for(stop.wait(), _INTERVAL)
            except TimeoutError:
                pass
    if stop.is_set():
        return
    ready = asyncio.Event()
    async with egress_grants.listen(), asyncio.TaskGroup() as tasks:
        heartbeat = tasks.create_task(_heartbeats(budget, ready))
        cleanup = None
        started = False
        try:
            await manager.start()
            started = True
            ready.set()
            cleanup = tasks.create_task(_cleanup_volumes())
            await stop.wait()
        finally:
            ready.clear()
            heartbeat.cancel()
            if cleanup:
                cleanup.cancel()
            _HEALTH.unlink(missing_ok=True)
            try:
                async with asyncio.timeout(3):
                    await _report(budget, False)
            except (OSError, ValueError, httpx.HTTPError, TimeoutError):
                pass
            if started:
                async with asyncio.timeout(45):
                    await manager.stop()


if __name__ == "__main__":
    # Installed deployers can retain the previous module command while adopting a new image.
    native = "/usr/local/bin/logos-agent-worker"
    if sys.argv[1:] == ["--healthcheck"]:
        if os.path.isfile(native):
            os.execv(native, [native, "--healthcheck"])
        sys.exit(0 if _HEALTH.exists() and 0 <= time.time() - _HEALTH.stat().st_mtime < 30 else 1)
    if sys.argv[1:]:
        raise SystemExit("usage: python -m app.worker [--healthcheck]")
    if os.path.isfile(native):
        os.execv(native, [native])
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s [%(name)s] %(message)s")
    logging.getLogger("httpx").setLevel(logging.WARNING)
    asyncio.run(run())
