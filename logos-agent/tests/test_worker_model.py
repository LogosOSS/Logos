import runpy
import sys
from unittest.mock import AsyncMock, Mock

import httpx
import pytest
from app import egress_proxy, worker_client, worker_model
from fastapi import FastAPI, HTTPException, Request


class Answer(httpx.AsyncByteStream):
    def __init__(self):
        self.closed = False

    async def __aiter__(self):
        yield b"event: message\n"
        yield b"data: done\n\n"

    async def aclose(self):
        self.closed = True


@pytest.mark.parametrize("mode", ["local", "cloud"])
async def test_core_gateway_streams_worker_requests(monkeypatch, mode):
    original_client = httpx.AsyncClient
    core = FastAPI()
    core.include_router(worker_model.core_router, prefix="/worker/v1")

    def authenticate(request: Request):
        if request.headers.get("authorization") != "Bearer worker":
            raise HTTPException(401)
        return "dev-agent"

    core.dependency_overrides[worker_model.require_worker] = authenticate
    core_http = httpx.ASGITransport(app=core)
    seen = []
    answer = Answer()
    grant = "Bearer " + "A" * 43

    async def gateway(req):
        seen.append((req, await req.aread()))
        return httpx.Response(200, stream=answer, headers={"content-type": "text/event-stream", "Authorization": "up"})

    sockets = []
    monkeypatch.setattr(worker_model.httpx, "AsyncHTTPTransport", lambda *, uds: sockets.append(uds) or object())

    def client(**kwargs):
        assert not kwargs["trust_env"]
        return original_client(transport=httpx.MockTransport(gateway))

    monkeypatch.setattr(worker_model.httpx, "AsyncClient", client)
    monkeypatch.setattr(worker_model, "settings", Mock(internal_secret="core"))
    async with original_client(transport=core_http, base_url="http://core") as client_http:
        response = await client_http.post(
            f"/worker/v1/model/{mode}/v1/messages?beta=true",
            content=b'{"stream":true}',
            headers={
                "authorization": "Bearer worker",
                "anthropic-version": "version",
                "x-api-key": "user-key",
                "x-forwarded-for": "1.1.1.1",
                "x-logos-worker-address": "172.22.0.8",
                "x-logos-session-grant": grant,
            },
        )
    assert response.status_code == 200 and response.content == b"event: message\ndata: done\n\n"
    assert answer.closed and "authorization" not in response.headers
    ((request, body),) = seen
    assert sockets == [f"/run/logos-agent-{mode}/gateway.sock"]
    assert str(request.url) == "http://localhost/v1/messages?beta=true" and body == b'{"stream":true}'
    assert request.headers.get("authorization") == (grant if mode == "cloud" else None)
    assert request.headers["x-logos-worker-address"] == worker_model._address("dev-agent", "172.22.0.8")
    assert request.headers["x-logos-worker-proof"] == "Bearer core"
    assert not any(name in request.headers for name in ("x-api-key", "x-forwarded-for", "x-logos-session-grant"))


@pytest.mark.parametrize(
    ("path", "method", "status"),
    [
        ("/worker/v1/store/get_session", "GET", 404),
        ("/internal/agent_credentials", "GET", 404),
        ("/worker/v1/model/cloud/v1/models", "GET", 404),
        ("/worker/v1/model/cloud/v1/messages", "GET", 404),
        ("/worker/v1/model/cloud/v1/messages", "POST", 403),
    ],
)
async def test_core_only_forwards_cloud_messages_with_a_session_grant(monkeypatch, path, method, status):
    core = FastAPI()
    core.include_router(worker_model.core_router, prefix="/worker/v1")
    core.dependency_overrides[worker_model.require_worker] = lambda: "dev-agent"
    monkeypatch.setattr(worker_model, "settings", Mock(internal_secret="core"))
    forward = AsyncMock()
    monkeypatch.setattr(worker_model, "_forward", forward)
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=core), base_url="http://core") as c:
        response = await c.request(method, path, headers={"x-logos-worker-address": "172.22.0.8"})
    assert response.status_code == status
    forward.assert_not_awaited()


async def test_worker_egress_requires_the_private_socket_before_reporting_healthy(monkeypatch):
    monkeypatch.delenv("LOGOS_AGENT_EGRESS_GRANT_SOCKET", raising=False)
    with pytest.raises(RuntimeError, match="requires the worker grant socket configuration"):
        await egress_proxy.serve()


async def test_worker_egress_drops_grant_when_core_goes_away(grant_socket, monkeypatch):
    proxy = egress_proxy.EgressProxy()
    grant = {"status": "running", "token_hash": egress_proxy.token_hash("s"), "hosts": ["example.org"]}
    rpc = AsyncMock(side_effect=[grant, httpx.ConnectError("offline")])
    monkeypatch.setattr(worker_client, "post", rpc)
    clock = Mock(side_effect=[0, egress_proxy.GRANT_TTL_S + 1])
    monkeypatch.setattr(egress_proxy, "time", Mock(monotonic=clock))
    assert egress_proxy.authorised(await proxy._grant(13, "s"), "example.org")
    assert not egress_proxy.authorised(await proxy._grant(13, "s"), "example.org")


async def test_disconnect_cancels_the_upstream_even_before_the_model_replies(monkeypatch):
    import asyncio

    closed = asyncio.Event()

    async def model_with_no_headers(req):
        await req.aread()
        try:
            await asyncio.Event().wait()
        finally:
            closed.set()

    original = httpx.AsyncClient
    monkeypatch.setattr(
        worker_model.httpx, "AsyncClient", lambda **_: original(transport=httpx.MockTransport(model_with_no_headers))
    )
    events = iter([{"type": "http.request", "body": b"{}", "more_body": False}, {"type": "http.disconnect"}])

    async def receive():
        return next(events)

    request = Request({"type": "http", "method": "POST", "headers": [], "query_string": b""}, receive)
    with pytest.raises(HTTPException) as result:
        async with asyncio.timeout(1):
            await worker_model._forward(request, "local", "messages", {})
    assert result.value.status_code == 499
    assert closed.is_set()


@pytest.mark.parametrize("args", [["local"], ["cloud"], [], ["egress"], ["local", "/v1/messages"]])
def test_installed_compose_relay_command(monkeypatch, args):
    launch = Mock(side_effect=SystemExit(0))
    monkeypatch.setattr("os.execl", launch)
    monkeypatch.setattr(sys, "argv", ["worker_model", *args])
    monkeypatch.delitem(sys.modules, "app.worker_model")
    with pytest.raises(SystemExit) as stopped:
        runpy.run_module("app.worker_model", run_name="__main__")
    if args in (["local"], ["cloud"]):
        assert stopped.value.code == 0
        launch.assert_called_once_with("/usr/local/bin/logos-model-relay", "logos-model-relay", args[0])
    else:
        assert "usage:" in str(stopped.value)
        launch.assert_not_called()
