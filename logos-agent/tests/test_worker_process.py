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


async def test_failed_workspace_cleanup_is_retried_and_only_owned_volumes_are_removed(monkeypatch):
    pending = {"id": 5, "volume_name": "logos_agent_ws_a", "cache_name": "logos_agent_cache_a"}
    removals = AsyncMock(side_effect=[OSError("busy"), None, None])
    monkeypatch.setattr(docker_engine, "remove_volume", removals)
    post = AsyncMock(
        side_effect=[
            [{**pending, "volume_name": "logos_agent_ws_invalid/name"}],
            [pending],  # Checkout is still mounted; leave this command pending.
            [pending],
            {},
        ]
    )
    monkeypatch.setattr(worker.worker_client, "post", post)
    # End the loop after its last poll; cancellation propagates immediately.
    monkeypatch.setattr(worker.asyncio, "sleep", AsyncMock(side_effect=[None, None, asyncio.CancelledError]))
    with pytest.raises(asyncio.CancelledError):
        await worker._cleanup_volumes()
    assert removals.await_args_list == [call("logos_agent_ws_a"), call("logos_agent_ws_a"), call("logos_agent_cache_a")]
    assert post.await_args_list == [call("volumes/pending", {})] * 3 + [call("volumes/5/removed", {})]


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
