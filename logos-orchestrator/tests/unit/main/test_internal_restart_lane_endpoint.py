"""The restart endpoint: a lane restarts in place from the stored node configuration.

Everything that makes a restart wrong is refused before the lane is touched.
The lane keeps its id, so its lock and its place in the planner's records stay.
"""

from __future__ import annotations

import asyncio
import json
from unittest.mock import AsyncMock, MagicMock

import pytest

import logos as main_mod
from logos.benchmarks.reservations import BenchmarkReservations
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

    def release_after(provider_id, lane_id, answer):
        # The real planner keeps the hold until a status shows the outcome (see test_cold_mark_lifetime); here the
        # answer stands for it.
        if answer is None:
            planner._release_lane_cold(provider_id, lane_id)
            return None

        async def settle():
            try:
                await asyncio.shield(answer)
            except Exception:  # noqa: BLE001 - the session ended
                pass
            planner._release_lane_cold(provider_id, lane_id)

        return asyncio.get_running_loop().create_task(settle())

    planner.release_lane_after_command.side_effect = release_after
    monkeypatch.setattr(internal_mod, "_INTERNAL_SECRET", "secret")
    monkeypatch.setattr(main_mod, "_logosnode_registry", registry)
    monkeypatch.setattr(main_mod, "_capacity_planner", planner)
    reservations = BenchmarkReservations()
    if reserved:
        reservations.reserve(1, "*", 7)
    monkeypatch.setattr(internal_mod, "benchmark_reservations", reservations)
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


@pytest.mark.asyncio
async def test_a_manual_benchmark_of_one_model_blocks_the_restart(monkeypatch):
    registry, planner = _setup(monkeypatch)
    internal_mod.benchmark_reservations.reserve(1, "org/model-a", 5)

    response = await _call()

    assert response.status_code == 409
    assert "reserved for benchmarks" in json.loads(response.body)["error"]
    registry.send_command.assert_not_awaited()
    planner._hold_lane_cold.assert_not_called()


@pytest.mark.asyncio
async def test_a_benchmark_that_reserves_the_worker_while_the_lane_drains_stops_the_restart(monkeypatch):
    registry, planner = _setup(monkeypatch, _snapshot(active_requests=1))

    async def drained(_seconds):
        internal_mod.benchmark_reservations.reserve(1, "org/model-a", 5)
        busy["value"]["runtime"]["lanes"][0]["active_requests"] = 0

    busy = {"value": registry.peek_runtime_snapshot(1)}
    monkeypatch.setattr(internal_mod, "_LANE_RESTART_IDLE_WAIT_S", 5.0)
    monkeypatch.setattr(internal_mod.asyncio, "sleep", drained)

    response = await _call()

    assert response.status_code == 409
    assert "reserved for benchmarks" in json.loads(response.body)["error"]
    registry.send_command.assert_not_awaited()
    planner._release_lane_cold.assert_called_once_with(1, "lane-1")
    assert not internal_mod._restarting_lanes


@pytest.mark.asyncio
async def test_the_guards_stay_until_the_worker_answers_a_command_that_timed_out(monkeypatch):
    from logos.logosnode_registry import LogosNodeCommandError

    answer: asyncio.Future = asyncio.get_running_loop().create_future()

    async def timing_out(*_args, on_dispatched=None, **_kwargs):
        on_dispatched(answer)
        raise LogosNodeCommandError("timed out")

    _, planner = _setup(monkeypatch, send=timing_out)

    response = await _call()

    assert response.status_code == 502
    # The worker goes on restarting: no other restart is accepted and the lane stays out of the rotation.
    planner._release_lane_cold.assert_not_called()
    assert (1, "lane-1") in internal_mod._restarting_lanes
    again = await _call()
    assert again.status_code == 409
    assert "already restarting" in json.loads(again.body)["error"]

    answer.set_result({"restarted": True})
    for _ in range(5):
        await asyncio.sleep(0)

    planner._release_lane_cold.assert_called_once_with(1, "lane-1")
    assert not internal_mod._restarting_lanes


@pytest.mark.asyncio
async def test_the_guards_go_when_the_session_ends_without_an_answer(monkeypatch):
    from logos.logosnode_registry import LogosNodeOfflineError

    answer: asyncio.Future = asyncio.get_running_loop().create_future()

    async def offline(*_args, on_dispatched=None, **_kwargs):
        on_dispatched(answer)
        raise LogosNodeOfflineError("worker went away")

    _, planner = _setup(monkeypatch, send=offline)

    response = await _call()
    assert response.status_code == 503
    planner._release_lane_cold.assert_not_called()

    answer.set_exception(LogosNodeOfflineError("session ended"))
    for _ in range(5):
        await asyncio.sleep(0)

    planner._release_lane_cold.assert_called_once_with(1, "lane-1")
    assert not internal_mod._restarting_lanes
