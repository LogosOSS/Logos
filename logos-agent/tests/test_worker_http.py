"""Exercise worker HTTP requests and the operator responses they complete."""

import asyncio
import hashlib
import json
from dataclasses import replace
from datetime import datetime, timezone
from functools import partial
from unittest.mock import AsyncMock, MagicMock
from uuid import uuid4

import httpx
import pytest
from app import main, worker, worker_client, worker_control
from app.artifacts import fetch_assessment
from app.auth import require_agent_operator
from fastapi import FastAPI


@pytest.fixture
def worker_api(monkeypatch, tmp_path):
    owner = "test-worker"
    key = uuid4().hex
    (tmp_path / "key").write_text(key)
    (tmp_path / "registry").write_text(json.dumps({owner: hashlib.sha256(key.encode()).hexdigest()}))
    (tmp_path / ".worker-identity.json").write_text(json.dumps({"installation_id": str(uuid4())}))
    monkeypatch.setenv("LOGOS_AGENT_WORKER_KEY_FILE", str(tmp_path / "key"))
    monkeypatch.setenv("LOGOS_AGENT_WORKER_KEYS_FILE", str(tmp_path / "registry"))
    monkeypatch.setenv("LOGOS_AGENT_IDENTITY_DIR", str(tmp_path))
    monkeypatch.setenv("LOGOS_AGENT_CORE_URL", "https://core.invalid/api/agent/")
    monkeypatch.setenv("LOGOS_AGENT_WORKER_ID", owner)
    monkeypatch.setenv("LOGOS_AGENT_ENVIRONMENT", "test")
    monkeypatch.setattr(worker_control, "_pending", {})
    monkeypatch.setattr(worker_control, "_last_logged_state", None)
    monkeypatch.setitem(main.app.dependency_overrides, require_agent_operator, lambda: None)
    conn = AsyncMock()
    conn.__aenter__.return_value = conn
    monkeypatch.setattr(main.db, "sessionmaker", lambda: lambda: conn)
    app = FastAPI()
    app.mount("/api/agent", main.app)
    factory = partial(httpx.AsyncClient, transport=httpx.ASGITransport(app=app))
    monkeypatch.setattr(worker_client.httpx, "AsyncClient", factory)
    return conn


async def next_command(owner):
    while not (commands := worker_control._take_commands(owner)):
        await asyncio.sleep(0)
    (command,) = commands
    return command


def heartbeat(ready=True):
    return {"ready": ready, "resources": {"session_memory_mb": 512, "budget_mb": 1024}}


@pytest.mark.parametrize("registered, legacy", [(None, False), (datetime.now(timezone.utc), True)])
async def test_failed_registration_does_not_commit_or_deliver_pending_work(worker_api, registered, legacy):
    worker_api.scalar.side_effect = [registered, legacy]
    with pytest.raises(httpx.HTTPStatusError) as rejected:
        await worker_client.post("heartbeat", heartbeat())
    assert rejected.value.response.status_code == 409
    worker_api.commit.assert_not_awaited()


@pytest.fixture
def ready_worker(monkeypatch):
    now = datetime.now(timezone.utc)
    status = worker_control.Status("test-worker", now, True, worker_control.Resources(**heartbeat()["resources"]))
    monkeypatch.setattr(worker_control, "status", AsyncMock(return_value=status))
    return status


@pytest.mark.parametrize("exists", [True, False])
async def test_model_messages_cross_both_sides_of_the_worker_protocol(
    worker_api, ready_worker, monkeypatch, tmp_path, exists
):
    monkeypatch.setattr(main.db, "get_session", AsyncMock(return_value={"id": 7, "worker_id": ready_worker.worker_id}))
    monkeypatch.setattr(main, "artifact_dir", lambda _: pytest.fail("assigned artifact was read from Core disk"))
    monkeypatch.setattr(worker, "artifact_dir", lambda session_id: tmp_path / str(session_id))
    (tmp_path / "7").mkdir()
    messages = {"messages": [{"id": uuid4().hex, "actor": "main", "text": "Reply from the worker"}], "omitted": 0}
    if exists:
        (tmp_path / "7" / "messages.json").write_text(json.dumps(messages))
    worker_api.scalar.side_effect = [ready_worker.last_contact, False] * 3 + [1, 1]
    async with httpx.AsyncClient() as operator, asyncio.timeout(3), asyncio.TaskGroup() as tasks:
        request = tasks.create_task(operator.get(worker_client.core_url() + "/sessions/7/messages"))
        while not worker_control._pending:
            await asyncio.sleep(0)
        assert (await worker_client.post("heartbeat", heartbeat(False)))["commands"] == []
        (command,) = (await worker_client.post("heartbeat", heartbeat()))["commands"]
        assert command["operation"] == "messages" and command["arguments"] == {"session_id": 7}
        assert (await worker_client.post("heartbeat", heartbeat()))["commands"] == []
        await worker._reply(command)
        response = await request
        assert response.status_code == 200
        assert [m["text"] for m in response.json()["messages"]] == (["Reply from the worker"] if exists else [])
        duplicate = await operator.post(
            worker_client.url(f"replies/{command['id']}?code=200"),
            headers=worker_client.headers(),
            content=b"duplicate",
        )
        assert duplicate.status_code == 404
        assert not worker_control._pending


async def test_cancelled_operator_and_oversized_stream_never_publish_partial_bytes(worker_api, ready_worker):
    worker_api.scalar.return_value = 1
    owner = ready_worker.worker_id
    async with httpx.AsyncClient() as sender, asyncio.timeout(3):
        read = asyncio.create_task(worker_control.call(owner, "messages", session_id=7))
        while not worker_control._pending:
            await asyncio.sleep(0)
        (key,) = worker_control._pending
        url = worker_client.url(f"replies/{key}?code=200")
        kwargs = {"headers": worker_client.headers()}
        assert (await sender.post(url, content=b"unsolicited", **kwargs)).status_code == 404
        assert worker_control._take_commands("another-worker") == []
        worker_control._take_commands(owner)

        async def oversized():
            yield b"a" * (512 * 1024)
            yield b"b"

        assert (await sender.post(url, content=oversized(), **kwargs)).status_code == 413
        assert not read.done()

        async def abandoned():
            yield b"first part"
            read.cancel()
            with pytest.raises(asyncio.CancelledError):
                await read
            yield b"last part"

        assert (await sender.post(url, content=abandoned(), **kwargs)).status_code == 404
        assert not worker_control._pending


async def test_missing_registration_and_invalid_installation_reject_operator_replies(worker_api):
    worker_api.scalar.return_value = None
    async with httpx.AsyncClient() as sender:
        url = worker_client.url(f"replies/{uuid4()}?code=200")
        headers = worker_client.headers()
        assert (await sender.post(url, headers=headers)).status_code == 409
        headers["X-Logos-Installation"] = "invalid"
        assert (await sender.post(url, headers=headers)).status_code == 401
        worker_api.scalar.assert_awaited_once()


async def test_volume_acknowledgement_is_authenticated_before_deletion(worker_api):
    row = {"id": 5, "volume_name": "logos_agent_ws_test", "cache_name": "logos_agent_cache_test"}
    result = MagicMock()
    result.mappings.return_value.all.return_value = [row]
    worker_api.execute.return_value = result
    worker_api.scalar.return_value = 1
    assert await worker_client.post("volumes/pending", {}) == [row]
    assert await worker_client.post("volumes/pending", {"after": 4}) == [row]
    assert worker_api.execute.await_args.args[1] == {"after": 4}
    worker_api.scalar.return_value = None
    with pytest.raises(httpx.HTTPStatusError) as denied:
        await worker_client.post("volumes/5/removed", {})
    assert denied.value.response.status_code == 409
    worker_api.commit.assert_not_awaited()
    worker_api.scalar.return_value = 1
    assert await worker_client.post("volumes/5/removed", {}) == {"ok": True}
    worker_api.commit.assert_awaited_once()


@pytest.mark.parametrize("name", ["../sibling.png", r"screenshots\other.png", ".state", ""])
async def test_worker_refuses_invalid_screenshot_names(name):
    with pytest.raises(ValueError, match="Invalid screenshot name"):
        await worker._execute("screenshot", {"session_id": 1, "name": name})


async def test_invalid_operation_cannot_read_other_session_directories():
    with pytest.raises(ValueError, match="Invalid session ID"):
        await worker._execute("messages", {"session_id": 0})
    with pytest.raises(ValueError, match="Unknown operator request"):
        await worker._execute("read", {"session_id": 1, "name": "secret.txt"})


@pytest.mark.parametrize("key", ["short", "a" * 32 + "\x00", "é" * 32])
def test_invalid_key_file_rejected_before_connection(worker_api, tmp_path, key):
    (tmp_path / "key").write_text(key)
    with pytest.raises(ValueError, match="printable ASCII"):
        worker_client.headers()


async def test_worker_artifact_io_error_reaches_operator_without_leaking_its_path(
    worker_api, ready_worker, monkeypatch, tmp_path
):
    owner = ready_worker.worker_id
    (tmp_path / "screenshots").mkdir()
    (tmp_path / "screenshots" / "image.png").symlink_to(tmp_path / "private")
    monkeypatch.setattr(worker, "artifact_dir", lambda _: tmp_path)
    monkeypatch.setattr(main.db, "get_session", AsyncMock(return_value={"id": 42, "worker_id": owner}))
    worker_api.scalar.return_value = 1
    async with httpx.AsyncClient() as operator, asyncio.timeout(3), asyncio.TaskGroup() as tasks:
        request = tasks.create_task(operator.get(worker_client.core_url() + "/sessions/42/screenshots/image.png"))
        await worker._reply(await next_command(owner))
        failed = await request
    assert failed.status_code == 503
    assert failed.json() == {"detail": "Worker data unavailable"}


async def test_workspace_storage_reports_worker_disks_and_only_names_the_operator_requested(worker_api, monkeypatch):
    now = datetime.now(timezone.utc)
    owner = "test-worker"
    row = {"worker_id": owner, "last_contact": now, "healthy": True, "resources": heartbeat()["resources"]}
    result = MagicMock()
    result.mappings.return_value.one_or_none.return_value = row
    worker_api.execute.return_value = result
    worker_api.scalar.return_value = 1
    workspace = {"id": 5, "name": "work", "volume_name": "logos_agent_ws_test"}
    monkeypatch.setattr(main.db, "list_workspaces", AsyncMock(return_value=[{**workspace, "created_by": "operator"}]))
    read_disk = AsyncMock(return_value=main.WorkspaceStorage(workspace_used_bytes={5: 321}))
    monkeypatch.setattr(worker.workspace_storage, "read", read_disk)
    async with httpx.AsyncClient() as operator, asyncio.timeout(3), asyncio.TaskGroup() as tasks:
        endpoint = worker_client.core_url() + "/workspace-storage"
        request = tasks.create_task(operator.get(endpoint))
        await worker._reply(await next_command(owner))
        assert (await request).json()["workspace_used_bytes"] == {"5": 321}
        read_disk.assert_awaited_once_with([workspace])
        row["healthy"] = False
        assert (await operator.get(endpoint)).json()["workspace_used_bytes"] == {}
        assert not worker_control._pending


@pytest.mark.parametrize("has_baseline", [True, False])
async def test_assessment_returns_trusted_worker_baseline_or_a_bounded_error(
    worker_api, ready_worker, monkeypatch, tmp_path, has_baseline
):
    artifacts = tmp_path / "artifacts" / "14"
    state = tmp_path / "state" / "14"
    artifacts.mkdir(parents=True)
    state.mkdir(parents=True)
    (artifacts / "security-assessment.json").write_text('{"rating":"review"}')
    sha = "a" * 40
    if has_baseline:
        (state / "checkout_baseline.json").write_text(json.dumps({"checkout_sha": sha}))
    monkeypatch.setattr(
        worker, "settings", replace(worker.settings, artifact_root=str(artifacts.parent), state_root=str(state.parent))
    )
    worker_api.scalar.return_value = 1
    async with asyncio.timeout(3):
        request = asyncio.create_task(fetch_assessment(ready_worker.worker_id, 14, "incident", True))
        await worker._reply(await next_command(ready_worker.worker_id))
        if has_baseline:
            assert await request == {"document": {"rating": "review"}, "checkout_sha": sha}
        else:
            with pytest.raises(ValueError, match="Missing or invalid assessment evidence"):
                await request


async def test_timeout_and_capacity_limit_release_operator_waiters(ready_worker, monkeypatch):
    timeout = asyncio.timeout
    monkeypatch.setattr(worker_control.asyncio, "timeout", lambda _: timeout(0))
    monkeypatch.setattr(worker_control, "_pending", {})
    with pytest.raises(main.HTTPException, match="did not answer") as late:
        await worker_control.call(ready_worker.worker_id, "cancel", session_id=2)
    assert late.value.status_code == 503 and not worker_control._pending
    # Fill all slots with live operator calls. Back pressure applies before allocation.
    monkeypatch.setattr(worker_control.asyncio, "timeout", timeout)
    calls = [
        asyncio.create_task(worker_control.call(ready_worker.worker_id, "storage", workspaces=[])) for _ in range(64)
    ]
    try:
        async with asyncio.timeout(2):
            while len(worker_control._pending) < len(calls):
                await asyncio.sleep(0)
            with pytest.raises(main.HTTPException, match="too many pending") as busy:
                await worker_control.call(ready_worker.worker_id, "cancel", session_id=2)
            assert busy.value.status_code == 503
    finally:
        for call in calls:
            call.cancel()
        await asyncio.gather(*calls, return_exceptions=True)
    assert not worker_control._pending


async def test_worker_handles_expired_operator_commands_without_replaying_cancellation(
    worker_api, monkeypatch, caplog, tmp_path
):
    monkeypatch.setattr(worker, "artifact_dir", lambda _: tmp_path)
    cancel = AsyncMock(return_value=True)
    monkeypatch.setattr(worker.manager, "cancel", cancel)
    command = {"id": str(uuid4()), "operation": "cancel", "arguments": {"session_id": 7}}
    worker_api.scalar.return_value = 1
    # The operator's connection closed before the response reached Core.
    await worker._reply(command)
    cancel.assert_awaited_once_with(7)
    assert "operator reply failed" not in caplog.text
    # A new command with an identity that has lost its binding is recorded as a transport failure.
    worker_api.scalar.return_value = None
    await worker._reply({**command, "id": str(uuid4()), "operation": "messages"})
    assert "operator reply failed" in caplog.text
    cancel.assert_awaited_once()
