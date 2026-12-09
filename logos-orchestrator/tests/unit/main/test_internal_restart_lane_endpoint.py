"""The restart endpoint: a lane restarts in place from the stored node configuration.

Everything that makes a restart wrong is refused before the lane is touched.
The lane keeps its id, so its lock and its place in the planner's records stay.
"""

from __future__ import annotations

import json
from unittest.mock import AsyncMock, MagicMock

import pytest

import logos as main_mod
from logos.dbutils.dbrequest import InternalRestartLaneRequest
from logos.routers import internal as internal_mod


def _request() -> MagicMock:
    request = MagicMock()
    request.headers.get = lambda key, default="": "Bearer secret" if key == "authorization" else default
    return request


def _snapshot(active_requests: int = 0) -> dict:
    return {
        "first_status_received": True,
        "runtime": {"lanes": [{"lane_id": "lane-1", "model": "org/model-a", "active_requests": active_requests}]},
    }


def _setup(monkeypatch, snap=None, *, calibrating=False, cordoned=False, reserved=False, send=None):
    snap = _snapshot() if snap is None else snap
    registry = MagicMock()
    registry.peek_runtime_snapshot = lambda pid: snap
    registry.is_calibrating = lambda pid: calibrating
    registry.is_cordoned = lambda pid: cordoned
    registry.send_command = send or AsyncMock(return_value={"lane_id": "lane-1", "restarted": True})
    planner = MagicMock()
    monkeypatch.setattr(internal_mod, "_INTERNAL_SECRET", "secret")
    monkeypatch.setattr(main_mod, "_logosnode_registry", registry)
    monkeypatch.setattr(main_mod, "_capacity_planner", planner)
    monkeypatch.setattr(internal_mod.benchmark_reservations, "is_nightly_reserved", lambda *a, **k: reserved)
    monkeypatch.setattr(internal_mod, "_LANE_RESTART_IDLE_WAIT_S", 0.0)
    internal_mod._restarting_lanes.clear()
    return registry, planner


def _call(lane_id: str = "lane-1"):
    payload = InternalRestartLaneRequest(provider_id=1, lane_id=lane_id)
    return internal_mod.internal_logosnode_restart_lane(payload, _request())


@pytest.mark.asyncio
async def test_restarts_the_lane_from_the_node_config_and_releases_the_routing_hold(monkeypatch):
    registry, planner = _setup(monkeypatch)

    response = await _call()

    assert response.status_code == 200
    params = registry.send_command.await_args.kwargs["params"]
    assert params == {
        "lane_id": "lane-1",
        "updates": {},
        "require_idle": True,
        "force_restart": True,
        "from_node_config": True,
    }
    planner._hold_lane_cold.assert_called_once_with(1, "lane-1")
    planner._release_lane_cold.assert_called_once_with(1, "lane-1")
    assert not internal_mod._restarting_lanes


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "options, text",
    [
        ({"calibrating": True}, "calibrating"),
        ({"cordoned": True}, "cordoned"),
        ({"reserved": True}, "reserved for benchmarks"),
    ],
)
async def test_refuses_before_touching_the_lane(monkeypatch, options, text):
    registry, planner = _setup(monkeypatch, **options)

    response = await _call()

    assert response.status_code == 409
    assert text in json.loads(response.body)["error"]
    registry.send_command.assert_not_awaited()
    planner._hold_lane_cold.assert_not_called()


@pytest.mark.asyncio
async def test_answers_404_for_an_unknown_lane(monkeypatch):
    _setup(monkeypatch)

    response = await _call("other")

    assert response.status_code == 404


@pytest.mark.asyncio
async def test_leaves_a_lane_that_does_not_drain_untouched(monkeypatch):
    registry, planner = _setup(monkeypatch, _snapshot(active_requests=2))

    response = await _call()

    assert response.status_code == 409
    assert "2 request" in json.loads(response.body)["error"]
    registry.send_command.assert_not_awaited()
    planner._release_lane_cold.assert_called_once_with(1, "lane-1")


@pytest.mark.asyncio
async def test_reports_a_refusal_of_the_worker(monkeypatch):
    from logos.logosnode_registry import LogosNodeCommandError

    _setup(monkeypatch, send=AsyncMock(side_effect=LogosNodeCommandError("spawn failed")))

    response = await _call()

    assert response.status_code == 502
    assert "spawn failed" in json.loads(response.body)["error"]
    assert not internal_mod._restarting_lanes
