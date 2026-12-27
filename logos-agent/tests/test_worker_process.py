"""Lifecycle of the outbound worker process at its asynchronous service boundaries."""

import asyncio
import logging
from dataclasses import replace
from unittest.mock import AsyncMock, Mock, call

import httpx
import pytest
from app import docker_engine, worker, worker_runtime
from app.memory_budget import Budget


@pytest.fixture
def runner(monkeypatch, tmp_path):
    budget = Budget(4096, 8192, "worker engine")
    monkeypatch.setenv("LOGOS_AGENT_WORKER_ID", "dev-agent")
    monkeypatch.setenv("LOGOS_AGENT_CORE_URL", "https://dev.example/api/agent")
    monkeypatch.setattr(worker, "_HEALTH", tmp_path / "health")
    monkeypatch.setattr(worker, "_INTERVAL", 0.001)
    monkeypatch.setattr(worker, "manager", AsyncMock())
    monkeypatch.setattr(worker.worker_store, "install_client", Mock())
    monkeypatch.setattr(worker.github, "verify_identities", AsyncMock(return_value=["verified"]))
    monkeypatch.setattr(worker.memory_budget, "establish", AsyncMock(return_value=budget))
    return budget


async def test_register_reconnect_report_local_resources_and_drain_on_exit(monkeypatch, runner, caplog):
    """The worker announces readiness only after registration and Docker checks; an outage preserves the runner."""
    caplog.set_level(logging.INFO, logger="app.worker")
    stop = asyncio.Event()
    first_loop = asyncio.Event()
    command_received = asyncio.Event()
    heartbeats = []
    command = {"id": "test-command", "operation": "storage", "arguments": {"workspaces": []}}
    monkeypatch.setattr(worker.docker_engine, "ping", AsyncMock(return_value=True))
    monkeypatch.setattr(worker.docker_engine, "image_present", AsyncMock(side_effect=[False, True, True, True]))
    monkeypatch.setattr(worker.memory_usage, "snapshot", lambda: {12: 1024})
    monkeypatch.setattr(worker, "held_memory_mb", lambda: 256)
    monkeypatch.setattr(worker.manager, "start", first_loop.wait)

    async def reply(received):
        assert received == command
        assert worker._HEALTH.exists()
        command_received.set()

    async def post(path, body):
        if path == "volumes/pending":
            return []
        assert path == "heartbeat"
        heartbeats.append(body)
        n = len(heartbeats)
        if n == 1:  # Registration can retry without starting the scheduler.
            assert not first_loop.is_set()
            raise httpx.ConnectError("unavailable")
        if n == 3:  # Manager.start is still blocked on its startup checks.
            first_loop.set()
        if n == 6:
            assert command_received.is_set() and worker._HEALTH.exists()
            raise httpx.ReadError("connection interrupted")
        if n == 7:
            stop.set()
        if n == 8:  # An offline Core must not prevent a graceful local shutdown.
            raise httpx.ReadError("Core stopped")
        return {"commands": [command] if n == 5 else [], "last_contact": "2026-01-01T12:00Z"}

    monkeypatch.setattr(worker, "_reply", reply)
    monkeypatch.setattr(worker.worker_client, "post", post)
    async with asyncio.timeout(2):
        await worker._serve(stop)

    assert [entry["ready"] for entry in heartbeats] == [False, False, False, False, True, True, True, False]
    reported = heartbeats[4]["resources"]
    assert reported["budget_mb"] == runner.budget_mb and reported["host_mb"] == runner.host_mb
    assert reported["memory"] == {"12": 1024} and reported["held_mb"] == 256
    assert "lost contact" in caplog.text and caplog.text.count("connected to https://dev.example") == 2
    assert not worker._HEALTH.exists()
    worker.manager.stop.assert_awaited_once()


@pytest.mark.parametrize("failure", ["threshold", "memory", "unregistered"])
async def test_runner_will_not_start_with_invalid_configuration_or_without_registration(monkeypatch, runner, failure):
    stop = asyncio.Event()

    async def registration(path, body):
        assert path == "heartbeat" and body["ready"] is False
        stop.set()
        raise httpx.ConnectError("offline")

    post = AsyncMock(side_effect=registration)
    monkeypatch.setattr(worker.worker_client, "post", post)
    if failure == "threshold":
        monkeypatch.setattr(
            worker, "settings", replace(worker.settings, pause_above_load=worker.settings.start_below_load)
        )
        with pytest.raises(ValueError, match="threshold"):
            await worker._serve(stop)
    elif failure == "memory":
        monkeypatch.setattr(worker.memory_budget, "establish", AsyncMock(return_value=None))
        with pytest.raises(RuntimeError, match="memory budget"):
            await worker._serve(stop)
    else:
        await worker._serve(stop)
    assert post.await_count == int(failure == "unregistered")
    worker.manager.start.assert_not_awaited()
    worker.manager.stop.assert_not_awaited()


def _queue(monkeypatch, rows, page=2):
    """A cleanup queue on Core that pages by `after` and forgets acknowledged entries."""
    queue = {row["id"]: row for row in rows}

    async def post(path, body):
        if path == "volumes/pending":
            return [row for key, row in sorted(queue.items()) if key > body["after"]][:page]
        queue.pop(int(path.split("/")[1]))
        return {}

    monkeypatch.setattr(worker.worker_client, "post", post)
    return queue


def _volumes(*ids):
    return [{"id": i, "volume_name": f"logos_agent_ws_{i}", "cache_name": f"logos_agent_cache_{i}"} for i in ids]


async def test_volume_that_cannot_be_removed_does_not_block_the_cleanup_queue(monkeypatch, caplog):
    rows = _volumes(1, 2, 3, 4, 5)
    rows[1]["volume_name"] = "logos_agent_ws_invalid/name"
    queue = _queue(monkeypatch, rows)

    async def remove(name):
        if name == "logos_agent_ws_1":
            raise OSError("busy")

    removals = AsyncMock(side_effect=remove)
    monkeypatch.setattr(docker_engine, "remove_volume", removals)
    await worker._sweep_volumes()
    # The busy checkout and the invalid name stay queued; every entry behind them is removed and acknowledged.
    assert sorted(queue) == [1, 2]
    removed = [entry.args[0] for entry in removals.await_args_list]
    assert removed == ["logos_agent_ws_1", *(f"logos_agent_{kind}_{i}" for i in (3, 4, 5) for kind in ("ws", "cache"))]
    assert "deferred for 2 volume(s) (OSError)" in caplog.text


async def test_cleanup_sweep_ends_when_core_ignores_the_queue_position(monkeypatch):
    pending = _volumes(5)
    post = AsyncMock(return_value=pending)
    monkeypatch.setattr(worker.worker_client, "post", post)
    monkeypatch.setattr(docker_engine, "remove_volume", AsyncMock(side_effect=OSError("busy")))
    await worker._sweep_volumes()
    assert post.await_args_list == [call("volumes/pending", {"after": 0}), call("volumes/pending", {"after": 5})]


@pytest.mark.parametrize(
    "state, managed, removed", [("exited", "true", True), ("running", "true", False), ("exited", None, False)]
)
async def test_retired_volume_takes_only_stopped_session_containers_with_it(monkeypatch, state, managed, removed):
    in_use = docker_engine.DockerError(409, "volume is in use")
    volume = AsyncMock(side_effect=[in_use, None])
    container = AsyncMock()
    labels = {"logos.agent.managed": managed} if managed else {}
    using = AsyncMock(return_value=[{"Id": "abc", "State": state, "Labels": labels}])
    monkeypatch.setattr(docker_engine, "remove_volume", volume)
    monkeypatch.setattr(docker_engine, "remove_container", container)
    monkeypatch.setattr(docker_engine, "containers_using_volume", using)
    if removed:
        await worker._remove_retired_volume("logos_agent_ws_a")
        container.assert_awaited_once_with("abc", force=False)
        assert volume.await_count == 2
    else:
        with pytest.raises(RuntimeError, match="mounted"):
            await worker._remove_retired_volume("logos_agent_ws_a")
        container.assert_not_awaited()
        assert volume.await_count == 1


async def test_cleanup_loop_survives_a_failed_sweep(monkeypatch):
    sweep = AsyncMock(side_effect=[httpx.ConnectError("offline"), None])
    monkeypatch.setattr(worker, "_sweep_volumes", sweep)
    # End the loop after its second sweep; cancellation propagates immediately.
    monkeypatch.setattr(worker.asyncio, "sleep", AsyncMock(side_effect=[None, asyncio.CancelledError]))
    with pytest.raises(asyncio.CancelledError):
        await worker._cleanup_volumes()
    assert sweep.await_count == 2


def test_agent_creation_intent_persists_and_cannot_be_replaced(tmp_path):
    session = tmp_path / "13"
    session.mkdir()
    worker_runtime.mark_agent_creation(session)
    assert (session / "agent-create-intent").is_file()
    with pytest.raises(FileExistsError):
        worker_runtime.mark_agent_creation(session)


async def test_engine_without_a_stable_id_cannot_be_bound(monkeypatch, tmp_path):
    monkeypatch.setenv("LOGOS_AGENT_IDENTITY_DIR", str(tmp_path))
    create = AsyncMock()
    monkeypatch.setattr(docker_engine, "ensure_volume", create)
    await worker_runtime.bind_engine()
    create.assert_not_awaited()
    with worker_runtime.identity_lock("https://core.example/api/agent", "dev-worker"):
        monkeypatch.setattr(
            docker_engine, "inspect_volume", AsyncMock(return_value={"Labels": worker_runtime.container_labels()})
        )
        monkeypatch.setattr(docker_engine, "_request", AsyncMock(return_value=httpx.Response(200, json={})))
        with pytest.raises(RuntimeError, match="did not provide its ID"):
            await worker_runtime.bind_engine()
        assert not (tmp_path / ".docker-engine").exists()
