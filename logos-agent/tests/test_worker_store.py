"""Client retry identity and the execution-only surface of the worker protocol."""

import asyncio
import time
from contextlib import nullcontext
from datetime import datetime, timezone
from unittest.mock import AsyncMock, MagicMock
from uuid import uuid4

import httpx
import pytest
from app import db, worker, worker_client, worker_rpc, worker_store
from fastapi import HTTPException


@pytest.mark.parametrize("failure", [None, 408, 429, 503])
async def test_worker_retries_a_lost_claim_reply_with_the_same_identity(monkeypatch, failure):
    stamp = datetime.now(timezone.utc)
    error = httpx.ReadError("lost reply")
    if failure:
        request = httpx.Request("POST", "https://core.invalid/store/claim_session")
        error = httpx.HTTPStatusError("retry", request=request, response=httpx.Response(failure, request=request))
    post = AsyncMock(side_effect=[error, {"id": 13, "started_at": stamp.isoformat()}])
    monkeypatch.setattr(worker_client, "post", post)
    monkeypatch.setattr(worker_rpc.asyncio, "sleep", AsyncMock())
    monkeypatch.setattr(worker_rpc, "enabled", True)
    row = await db.claim_session(13, memory_mb=256)
    assert row == {"id": 13, "started_at": stamp}
    first, replay = (call.args for call in post.await_args_list)
    assert first == replay
    path, body = first
    assert path == "store/claim_session"
    assert body["session_id"] == 13 and body["memory_mb"] == 256
    assert body["_request_id"] and body["_issued_at"]
    with pytest.raises(RuntimeError, match="dedicated worker uses HTTPS"):
        db.engine()


async def test_worker_does_not_retry_rejected_credentials(monkeypatch):
    request = httpx.Request("POST", "https://core.invalid/worker/v1/store/get_controls")
    response = httpx.Response(401, request=request)
    post = AsyncMock(side_effect=httpx.HTTPStatusError("revoked", request=request, response=response))
    monkeypatch.setattr(worker_client, "post", post)
    monkeypatch.setattr(worker_rpc, "enabled", True)
    with pytest.raises(httpx.HTTPStatusError):
        await worker_rpc.call("get_controls", {})
    post.assert_awaited_once_with("store/get_controls", {})


def test_store_exposes_only_the_runner_operations():
    protected = {
        "engine",
        "sessionmaker",
        "active_user_role",
        "set_controls",
        "save_agent_inference_selection",
        "create_session",
        "delete_workspace",
        "load_deploy_key_pem",
        "agent_cloud_allowed_for_repository",
        "agent_cloud_deployments",
    }
    assert not protected.intersection(worker_rpc.handlers)
    assert "analysis_checkout_key" in worker_rpc.handlers
    assert "fleet_configuration_key" in worker_rpc.handlers
    assert "reachable_deployments" in worker_rpc.handlers
    assert worker_store.router.routes


@pytest.mark.parametrize("offset,expired", [(-86401, True), (3600, False)])
async def test_core_distinguishes_expired_write_from_clock_disagreement(offset, expired):
    conn = AsyncMock()
    lookup = MagicMock()
    lookup.mappings.return_value.first.return_value = None
    conn.execute.return_value = lookup
    body = {"_request_id": str(uuid4()), "_issued_at": int(time.time()) + offset, "session_id": 13}
    with pytest.raises(HTTPException) as failed:
        await worker_store._write(conn, "dev-agent", "claim_session", body)
    assert failed.value.status_code == 409
    assert (failed.value.headers or {}).get(worker_rpc.ERROR_HEADER) == (worker_rpc.EXPIRED_WRITE if expired else None)


@pytest.mark.parametrize("expired", [False, True])
async def test_only_expired_write_restarts_supervision_without_resubmitting(monkeypatch, expired):
    monkeypatch.setenv("LOGOS_AGENT_CORE_URL", "https://core.invalid/api/agent")
    monkeypatch.setenv("LOGOS_AGENT_WORKER_ID", "dev-agent")
    monkeypatch.setattr(worker.worker_runtime, "identity_lock", lambda *_: nullcontext())
    monkeypatch.setattr(asyncio.get_running_loop(), "add_signal_handler", lambda *_: None)
    monkeypatch.setattr(worker_client, "headers", lambda: {})
    requests = []

    async def transport(request):
        requests.append(request)
        return httpx.Response(409, headers={worker_rpc.ERROR_HEADER: worker_rpc.EXPIRED_WRITE} if expired else {})

    pool = httpx.AsyncClient(transport=httpx.MockTransport(transport))
    monkeypatch.setattr(worker_client.httpx, "AsyncClient", lambda **_: pool)
    stopped = asyncio.Event()

    async def supervise(stop):
        try:
            async with asyncio.TaskGroup() as jobs:

                async def assigned_session():
                    try:
                        await worker_client.post("store/transition_session", {"session_id": 13, "target": "running"})
                    except httpx.HTTPStatusError:
                        assert not expired
                        stop.set()

                jobs.create_task(assigned_session())
                await stop.wait()
        finally:
            stopped.set()

    monkeypatch.setattr(worker, "_serve", supervise)
    async with asyncio.timeout(2):
        if expired:
            with pytest.raises(RuntimeError, match="reconcile assigned sessions"):
                await worker.run()
        else:
            await worker.run()
    assert stopped.is_set() and len(requests) == 1
