"""The Core keeps operator authorization separate from a revocable worker identity."""

import asyncio
import hashlib
import json
from datetime import datetime, timezone
from unittest.mock import AsyncMock
from uuid import uuid4

import httpx
import pytest
from app import main, worker_auth, worker_client, worker_control
from app.auth import require_agent_operator
from starlette.requests import Request


def test_key_rotation_and_environment_binding(tmp_path, monkeypatch):
    file = tmp_path / "keys.json"
    monkeypatch.setenv("LOGOS_AGENT_WORKER_KEYS_FILE", str(file))
    monkeypatch.setenv("LOGOS_AGENT_ENVIRONMENT", "dev")
    first = uuid4().hex
    second = uuid4().hex

    def request(key, env="dev", name="dev-agent-01"):
        headers = {
            "authorization": "Bearer " + key,
            "x-logos-worker": name,
            "x-logos-installation": str(uuid4()),
            "x-logos-environment": env,
        }
        return Request({"type": "http", "headers": [(k.encode(), v.encode()) for k, v in headers.items()]})

    def rotate(key):
        new = file.with_suffix(".new")
        new.write_text(json.dumps({"dev-agent-01": hashlib.sha256(key.encode()).hexdigest()}))
        new.replace(file)

    rotate(first)
    assert worker_auth.credential(request(first)) == "dev-agent-01"
    for invalid in [request(first, "test"), request(first, name="unknown-worker"), request(second)]:
        with pytest.raises(main.HTTPException) as exc:
            worker_auth.credential(invalid)
        assert exc.value.status_code == 401
    rotate(second)
    with pytest.raises(main.HTTPException) as revoked:
        worker_auth.credential(request(first))
    assert revoked.value.status_code == 401
    assert worker_auth.credential(request(second)) == "dev-agent-01"


@pytest.mark.parametrize("base", ["http://dev/api/agent", "https://key@dev/api/agent", "https://dev?token=key"])
def test_worker_rejects_an_unsafe_core_url(monkeypatch, base):
    monkeypatch.setenv("LOGOS_AGENT_CORE_URL", base)
    with pytest.raises(ValueError):
        worker_client.core_url()


async def test_remote_artifact_uses_the_assigned_worker_only(monkeypatch, tmp_path):
    owner = "dev-agent-01"
    worker = worker_control.Status(
        owner,
        datetime.now(timezone.utc),
        True,
        worker_control.Resources(max_parallel=2, session_memory_mb=2048, budget_mb=4096),
    )
    monkeypatch.setattr(worker_control, "status", AsyncMock(return_value=worker))
    monkeypatch.setattr(main.db, "get_session", AsyncMock(return_value={"id": 7, "worker_id": owner}))
    monkeypatch.setitem(main.app.dependency_overrides, worker_auth.require_worker, lambda: owner)
    monkeypatch.setitem(main.app.dependency_overrides, require_agent_operator, lambda: None)
    monkeypatch.setattr(main, "artifact_dir", lambda _: pytest.fail("Core tried its local artifact directory"))
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=main.app), base_url="https://core") as client:
        read = asyncio.create_task(client.get("/sessions/7/screenshots/report.png"))
        async with asyncio.timeout(2):
            while not (commands := worker_control._take_commands(owner)):
                await asyncio.sleep(0.01)
        assert len(commands) == 1
        (command,) = commands
        assert command["operation"] == "screenshot"
        assert command["arguments"] == {"session_id": 7, "name": "report.png"}
        assert worker_control._take_commands(owner) == []
        reply = await client.post(f"/worker/v1/replies/{command['id']}?code=200", content=b"png data")
        assert reply.status_code == 200 and (await read).content == b"png data"
        worker.healthy = False
        assert (await client.get("/sessions/7/screenshots/report.png")).status_code == 503


async def test_worker_credentials_cannot_call_operator_routes_and_operator_cannot_claim(monkeypatch):
    monkeypatch.setitem(main.app.dependency_overrides, require_agent_operator, lambda: None)
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=main.app), base_url="https://core") as client:
        assert (await client.post("/worker/v1/store/next_queued_session", json={})).status_code == 401
        monkeypatch.delitem(main.app.dependency_overrides, require_agent_operator)
        monkeypatch.setitem(main.app.dependency_overrides, worker_auth.require_worker, lambda: "dev-01")
        assert (await client.get("/sessions")).status_code == 401


async def test_rotation_keeps_the_same_inflight_write_until_an_authenticated_heartbeat(monkeypatch):
    rotated = False
    rejected = asyncio.Event()
    calls = []

    async def transport(request):
        if request.url.path.endswith("heartbeat"):
            return httpx.Response(200 if rotated else 401, json={})
        calls.append(request)
        rejected.set()
        return httpx.Response(200 if rotated else 401, json={"accepted": True})

    monkeypatch.setattr(worker_client, "headers", lambda: {"Authorization": "Bearer " + ("new" if rotated else "old")})
    monkeypatch.setenv("LOGOS_AGENT_CORE_URL", "https://dev/api/agent")
    async with httpx.AsyncClient(transport=httpx.MockTransport(transport)) as http:
        monkeypatch.setattr(worker_client, "_runner_http", http)
        monkeypatch.setattr(worker_client, "_next_contact", asyncio.Event())
        write = asyncio.create_task(worker_client.post("store/transition_session", {"_request_id": "original"}))
        await asyncio.wait_for(rejected.wait(), 1)
        with pytest.raises(httpx.HTTPStatusError):
            await worker_client.post("heartbeat", {})
        assert not write.done() and len(calls) == 1
        rotated = True
        await worker_client.post("heartbeat", {})
        assert await asyncio.wait_for(write, 1) == {"accepted": True}
        assert len(calls) == 2 and calls[0].content == calls[1].content
        assert calls[0].headers["authorization"] != calls[1].headers["authorization"]
