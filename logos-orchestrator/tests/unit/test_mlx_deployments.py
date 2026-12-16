"""Delivery of native Mac update orders over a worker session."""

import asyncio
import json
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock

import httpx
import pytest
from fastapi import WebSocketDisconnect

import logos as main_mod
from logos import mlx_deployments as relay
from logos.logosnode_registry import LogosNodeCommandRejectedError, LogosNodeOfflineError
from logos.node_maintenance import NodeMaintenance
from logos.routers import logosnode


@pytest.mark.parametrize("kind", ["worker", "core", "agent_worker", None])
async def test_only_a_released_worker_order_wakes_the_updater(monkeypatch, kind):
    registry = MagicMock()
    registry.peek_runtime_snapshot.return_value = {"runtime": {"version_checksum": "a" * 40}}
    registry.send_command = AsyncMock()
    registry.supports_action.side_effect = [True, False]
    orders = [{"kind": kind, "tag": "1.2.3", "id": "step"}] if kind else []
    calls = _webservice(monkeypatch, orders)
    await relay.relay_mlx_orders(registry, 42)
    assert calls == [
        ("/deployments/deployer/poll", {"kind": "worker", "wait_s": 25, "native_mlx": True, "version": "a" * 40})
    ]
    if kind == "worker":
        registry.send_command.assert_awaited_once_with(42, "update_mlx")
    else:
        registry.send_command.assert_not_awaited()


def _webservice(monkeypatch, orders):
    calls = []

    def handle(request):
        assert request.headers["authorization"] == "Bearer worker-key"
        calls.append((request.url.path, json.loads(request.content)))
        return httpx.Response(200, json={"orders": orders, "prefetch": {"tag": "1.2.3"}})

    client = httpx.AsyncClient(base_url="http://service", transport=httpx.MockTransport(handle))
    monkeypatch.setattr(relay.httpx, "AsyncClient", lambda **kwargs: client)
    monkeypatch.setenv("LOGOS_WEBSERVICE_URL", "http://service")
    db = MagicMock()
    db.get_provider.return_value = {"provider_type": "logosnode", "api_key": "worker-key"}
    monkeypatch.setattr(relay, "DBManager", MagicMock(return_value=MagicMock(__enter__=lambda self: db)))
    monkeypatch.setattr(relay.asyncio, "sleep", AsyncMock())
    return calls


@pytest.mark.parametrize("refused", [True, False])
async def test_explicit_refusal_closes_the_step_but_a_lost_reply_allows_redelivery(monkeypatch, refused):
    registry = MagicMock()
    failure = LogosNodeCommandRejectedError if refused else LogosNodeOfflineError
    registry.send_command = AsyncMock(side_effect=failure("unavailable"))
    registry.supports_action.side_effect = [True, False]
    calls = _webservice(monkeypatch, [{"kind": "worker", "id": "step"}])
    await relay.relay_mlx_orders(registry, 42)
    if refused:
        assert calls[1][0] == "/deployments/deployer/report"
        item = calls[1][1]["deployments"][0]
        assert item["id"] == "step" and "left running" in item["rejected"]
    else:
        assert len(calls) == 1


@pytest.mark.parametrize("advertised", [True, False])
async def test_hello_starts_at_most_one_relay_and_disconnect_stops_it(monkeypatch, advertised):
    registry = MagicMock()
    session = SimpleNamespace(session_id="test", actions={"update_mlx"} if advertised else set())
    registry.consume_ticket = AsyncMock(return_value=SimpleNamespace(provider_id=42, worker_id="worker"))
    registry.attach_session = AsyncMock(return_value=session)
    registry.detach_session = AsyncMock()
    registry.on_hello = AsyncMock()
    registry.peek_runtime_snapshot.return_value = None
    monkeypatch.setattr(main_mod, "_logosnode_registry", registry)
    monkeypatch.setattr(logosnode, "_is_tls_websocket", lambda socket: True)
    monkeypatch.setattr(logosnode, "_schedule_node_config_push", MagicMock())
    monkeypatch.setattr(logosnode, "_schedule_node_settings_push", MagicMock())
    monkeypatch.setattr(logosnode, "profile_sync", MagicMock())
    events = []

    async def relay_orders(reg, provider_id):
        events.append(("start", provider_id))
        try:
            await asyncio.Future()
        finally:
            events.append(("end", provider_id))

    monkeypatch.setattr(logosnode, "relay_mlx_orders", relay_orders)
    messages = [{"type": "hello", "actions": list(session.actions)}] * 2

    async def receive():
        if messages:
            return messages.pop()
        await asyncio.sleep(0)
        raise WebSocketDisconnect()

    socket = SimpleNamespace(accept=AsyncMock(), receive_json=receive)
    await logosnode.logosnode_session(socket, "token")
    assert events == ([("start", 42), ("end", 42)] if advertised else [])
    registry.detach_session.assert_awaited_once_with(42, socket)


def test_maintenance_status_contains_the_commit_of_the_current_session():
    registry = MagicMock()
    maintenance = NodeMaintenance(registry)
    registry.peek_runtime_snapshot.return_value = {"session_id": "new", "runtime": {"version_checksum": "a" * 40}}
    status = maintenance.status(42, "step")
    assert status["version_checksum"] == "a" * 40
    registry.peek_runtime_snapshot.return_value = None
    assert maintenance.status(42, "step")["version_checksum"] is None
