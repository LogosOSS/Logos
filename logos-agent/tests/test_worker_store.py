"""Client retry identity and the execution-only surface of the worker protocol."""

from datetime import datetime, timezone
from unittest.mock import AsyncMock

import httpx
import pytest
from app import db, worker_client, worker_rpc, worker_store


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
    assert "reachable_deployments" in worker_rpc.handlers
    assert worker_store.router.routes
