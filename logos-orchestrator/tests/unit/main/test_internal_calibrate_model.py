"""Calibrating one model of a node, called by the webservice."""

from __future__ import annotations

import json
from unittest.mock import AsyncMock, MagicMock

import pytest

import logos as main_mod
from logos.dbutils.dbrequest import InternalCalibrateRequest, InternalRetryCalibrationRequest
from logos.logosnode_registry import LogosNodeCommandError, LogosNodeOfflineError
from logos.routers import internal as internal_mod


def _request() -> MagicMock:
    request = MagicMock()
    request.headers.get = lambda key, default="": "Bearer secret" if key == "authorization" else default
    return request


def _node(monkeypatch, send=None, snap=None, needing=("org/a", "org/b")) -> MagicMock:
    monkeypatch.setattr(internal_mod, "_INTERNAL_SECRET", "secret")
    monkeypatch.setattr(internal_mod.benchmark_reservations, "owner", lambda *_a: None)
    registry = MagicMock()
    registry.peek_runtime_snapshot = lambda pid: (
        snap
        if snap is not None
        else {"first_status_received": True, "configured_models": ["org/a", "org/b", "org/done"]}
    )
    registry.send_command = send or AsyncMock(return_value={})
    monkeypatch.setattr(main_mod, "_logosnode_registry", registry)
    monkeypatch.setattr(main_mod, "_calibration_orchestrator", None)
    monkeypatch.setattr(internal_mod, "_find_uncalibrated_models_on_provider", lambda pid: list(needing))
    monkeypatch.setattr(internal_mod, "_resolve_provider_name", lambda pid: "node")
    return registry


@pytest.mark.asyncio
async def test_without_a_model_the_session_calibrates_everything_that_needs_it(monkeypatch):
    registry = _node(monkeypatch)

    result = await internal_mod.internal_logosnode_calibrate_uncalibrated(
        InternalCalibrateRequest(provider_id=1), _request()
    )

    assert result["models"] == ["org/a", "org/b"]
    assert "models" not in registry.send_command.call_args.kwargs["params"]


@pytest.mark.asyncio
async def test_with_a_model_only_that_model_is_sent_to_the_worker(monkeypatch):
    registry = _node(monkeypatch)

    result = await internal_mod.internal_logosnode_calibrate_uncalibrated(
        InternalCalibrateRequest(provider_id=1, model="org/b"), _request()
    )

    assert result["models"] == ["org/b"]
    assert registry.send_command.call_args.kwargs["params"]["models"] == ["org/b"]


@pytest.mark.asyncio
async def test_a_model_that_needs_no_calibration_starts_nothing(monkeypatch):
    registry = _node(monkeypatch)

    result = await internal_mod.internal_logosnode_calibrate_uncalibrated(
        InternalCalibrateRequest(provider_id=1, model="org/done"), _request()
    )

    assert result["count"] == 0
    assert "org/done does not need calibration" in result["message"]
    registry.send_command.assert_not_called()


async def _ask(monkeypatch, model, snap=None, skip=()):
    registry = _node(monkeypatch, snap=snap)
    if skip:
        orchestrator = MagicMock()
        orchestrator._capacity_skip_models = lambda pid: frozenset(skip)
        orchestrator._config.sleep_level = 1
        monkeypatch.setattr(main_mod, "_calibration_orchestrator", orchestrator)
    result = await internal_mod.internal_logosnode_calibrate_uncalibrated(
        InternalCalibrateRequest(provider_id=1, model=model), _request()
    )
    return registry, result


@pytest.mark.asyncio
async def test_a_model_too_large_for_the_node_is_refused_with_the_reason(monkeypatch):
    registry, result = await _ask(monkeypatch, "org/a", skip=("org/a",))

    assert result["count"] == 0 and "more memory" in result["message"]
    registry.send_command.assert_not_called()


@pytest.mark.asyncio
async def test_a_model_the_worker_cannot_calibrate_says_why(monkeypatch):
    snap = {
        "first_status_received": True,
        "configured_models": ["org/a"],
        "runtime": {
            "model_profiles": {"org/a": {"calibration_unsupported": True, "calibration_unsupported_reason": "no GPU"}}
        },
    }
    registry, result = await _ask(monkeypatch, "org/a", snap=snap)

    assert result["count"] == 0
    assert result["message"] == "Calibration is not supported for org/a: no GPU"
    registry.send_command.assert_not_called()


@pytest.mark.asyncio
async def test_a_model_the_worker_does_not_have_is_refused(monkeypatch):
    registry, result = await _ask(monkeypatch, "org/elsewhere")

    assert result["count"] == 0 and "not configured on this worker" in result["message"]
    registry.send_command.assert_not_called()


@pytest.mark.asyncio
async def test_an_offline_worker_is_a_503_and_a_refusal_a_409(monkeypatch):
    _node(monkeypatch, send=AsyncMock(side_effect=LogosNodeOfflineError("gone")))
    offline = await internal_mod.internal_logosnode_calibrate_uncalibrated(
        InternalCalibrateRequest(provider_id=1, model="org/a"), _request()
    )
    _node(monkeypatch, send=AsyncMock(side_effect=LogosNodeCommandError("busy")))
    refused = await internal_mod.internal_logosnode_calibrate_uncalibrated(
        InternalCalibrateRequest(provider_id=1, model="org/a"), _request()
    )

    assert (offline.status_code, refused.status_code) == (503, 409)


def _retry_node(monkeypatch, cleared_revision=7, send=None, snap=None, push=None):
    registry = _node(monkeypatch, send=send, snap=snap)
    cleared: list = []

    def _clear(provider_id, model):
        cleared.append((provider_id, model))
        return cleared_revision

    monkeypatch.setattr(internal_mod, "clear_unsupported_in_db", _clear)
    push = push or AsyncMock(return_value=None)
    monkeypatch.setattr(internal_mod.profile_sync, "push_profiles", push)
    monkeypatch.setattr(internal_mod.profile_sync.write_cache, "forget", MagicMock())
    return registry, cleared, push


def _retry(model="org/a"):
    return internal_mod.internal_logosnode_retry_calibration(
        InternalRetryCalibrationRequest(provider_id=1, model=model), _request()
    )


def _snapshot_with_verdict(model="org/a"):
    return {
        "first_status_received": True,
        "configured_models": ["org/a", "org/b", "org/huge"],
        "runtime": {"model_profiles": {model: {"calibration_unsupported": True}}},
    }


@pytest.mark.asyncio
async def test_retry_clears_the_verdict_delivers_it_and_calibrates_only_that_model(monkeypatch):
    registry, cleared, push = _retry_node(monkeypatch)

    result = await _retry()

    assert cleared == [(1, "org/a")]
    push.assert_awaited_once_with(1, ["org/a"], strict=True)
    assert result["models"] == ["org/a"]
    assert result["verdict_cleared"] is True
    # The runtime snapshot still carries the verdict, so the request must not depend on it.
    assert registry.send_command.call_args.kwargs["params"]["models"] == ["org/a"]


@pytest.mark.asyncio
async def test_retry_delivers_again_when_only_the_worker_still_has_the_verdict(monkeypatch):
    registry, _, push = _retry_node(monkeypatch, cleared_revision=None, snap=_snapshot_with_verdict())

    result = await _retry()

    push.assert_awaited_once_with(1, ["org/a"], strict=True)
    assert result["models"] == ["org/a"]
    assert result["verdict_cleared"] is False


@pytest.mark.asyncio
async def test_retry_of_a_model_without_a_verdict_answers_404_and_starts_nothing(monkeypatch):
    registry, _, push = _retry_node(monkeypatch, cleared_revision=None)

    response = await _retry()

    assert response.status_code == 404
    push.assert_not_awaited()
    registry.send_command.assert_not_called()


@pytest.mark.asyncio
async def test_retry_without_a_confirmed_delivery_starts_nothing_and_says_the_verdict_is_gone(monkeypatch):
    push = AsyncMock(side_effect=internal_mod.ProfileDeliveryError("timed out"))
    registry, _, _ = _retry_node(monkeypatch, push=push)

    response = await _retry()

    assert response.status_code == 503
    assert json.loads(response.body)["verdict_cleared"] is True
    registry.send_command.assert_not_called()


@pytest.mark.asyncio
async def test_retry_of_a_model_the_worker_does_not_have_clears_nothing(monkeypatch):
    registry, cleared, push = _retry_node(monkeypatch)

    result = await _retry("org/elsewhere")

    assert result["count"] == 0
    assert "not configured" in result["message"]
    assert cleared == []
    push.assert_not_awaited()
    registry.send_command.assert_not_called()


@pytest.mark.asyncio
async def test_retry_on_an_offline_worker_clears_nothing(monkeypatch):
    _, cleared, _ = _retry_node(monkeypatch)
    main_mod._logosnode_registry.peek_runtime_snapshot = lambda pid: None

    response = await _retry()

    assert response.status_code == 503
    assert cleared == []


@pytest.mark.asyncio
async def test_retry_reports_a_busy_worker_and_the_cleared_verdict(monkeypatch):
    _retry_node(monkeypatch, send=AsyncMock(side_effect=LogosNodeCommandError("session already running")))

    response = await _retry()

    assert response.status_code == 409
    assert json.loads(response.body)["verdict_cleared"] is True


@pytest.mark.asyncio
async def test_retry_of_a_model_too_large_for_the_node_starts_nothing(monkeypatch):
    registry, _, _ = _retry_node(monkeypatch, snap=_snapshot_with_verdict("org/huge"))
    orchestrator = MagicMock()
    orchestrator._capacity_skip_models = lambda pid: frozenset({"org/huge"})
    monkeypatch.setattr(main_mod, "_calibration_orchestrator", orchestrator)

    result = await _retry("org/huge")

    assert result["count"] == 0
    assert "needs more memory" in result["message"]
    assert result["verdict_cleared"] is True
    registry.send_command.assert_not_called()


@pytest.mark.asyncio
async def test_a_deleted_model_is_forgotten_by_every_node_and_the_workers_are_told(monkeypatch):
    from logos.dbutils.dbrequest import ModelDeletedRequest

    monkeypatch.setattr(internal_mod, "_INTERNAL_SECRET", "secret")
    db = MagicMock()
    db.forget_deleted_model.return_value = ([3, 7], {9: ["org/gone"]})
    db.forget_model_restore_records.return_value = {(4, "worker"): {}}
    planner, registry = MagicMock(), MagicMock()
    coordinator = MagicMock()
    monkeypatch.setattr(internal_mod._main, "_maintenance_coordinator", coordinator)
    registry.active_provider_ids.return_value = []
    monkeypatch.setattr(internal_mod._main, "_capacity_planner", planner)
    monkeypatch.setattr(internal_mod._main, "_logosnode_registry", registry)
    db_cls = MagicMock()
    db_cls.return_value.__enter__.return_value = db
    monkeypatch.setattr(internal_mod, "DBManager", db_cls)
    pushed_profiles, pushed_configs = [], []

    async def push_profiles(provider_id, models):
        pushed_profiles.append((provider_id, models))

    async def push_config(provider_id):
        pushed_configs.append(provider_id)

    resolved = []

    async def resolve(notification_type, match):
        resolved.append((notification_type, match))

    monkeypatch.setattr(internal_mod.profile_sync, "push_profiles", push_profiles)
    monkeypatch.setattr(internal_mod, "push_node_config", push_config)
    monkeypatch.setattr(internal_mod, "resolve_notifications", resolve)

    result = await internal_mod.internal_model_deleted(ModelDeletedRequest(model_name=" org/gone "), _request())

    db.forget_deleted_model.assert_called_once_with("org/gone")
    # The configuration and the restore records are deleted in separate transactions: the second one runs with the
    # restore records of every worker held.
    assert db.session.commit.call_count == 2
    # Saved lanes of offline workers and the intended lane sets must not bring the model back.
    db.forget_model_restore_records.assert_called_once_with("org/gone")
    planner.forget_restore_records.assert_called_once_with({(4, "worker"): {}})
    registry.forget_desired_lanes_of_model.assert_called_once_with("org/gone")
    # The calibration journal forgets the model too, with or without a live lane.
    coordinator.lane_restore.forget_model.assert_called_once_with("org/gone")
    planner.restore_records_held.assert_called_once_with()
    assert pushed_profiles == [(9, ["org/gone"])]
    assert pushed_configs == [3, 7]
    assert result == {"status": "ok", "nodes": [3, 7]}
    # The open notices of the model are done for every admin, for each worker that knew the model.
    assert resolved == [
        ("trust_remote_code_required", {"model": "org/gone", "provider_id": 3}),
        ("trust_remote_code_required", {"model": "org/gone", "provider_id": 7}),
        ("trust_remote_code_required", {"model": "org/gone", "provider_id": 9}),
        ("trust_remote_code_update", {"model": "org/gone"}),
    ]


@pytest.mark.asyncio
async def test_a_deleted_model_needs_the_internal_secret_and_a_name(monkeypatch):
    from fastapi import HTTPException

    from logos.dbutils.dbrequest import ModelDeletedRequest

    monkeypatch.setattr(internal_mod, "_INTERNAL_SECRET", "secret")
    unauthorized = MagicMock()
    unauthorized.headers.get = lambda key, default="": default
    with pytest.raises(HTTPException) as refused:
        await internal_mod.internal_model_deleted(ModelDeletedRequest(model_name="org/gone"), unauthorized)
    assert refused.value.status_code in (401, 403)

    with pytest.raises(HTTPException) as empty:
        await internal_mod.internal_model_deleted(ModelDeletedRequest(model_name="  "), _request())
    assert empty.value.status_code == 400


@pytest.mark.asyncio
async def test_a_deleted_model_stops_its_lanes_on_every_connected_worker(monkeypatch):
    registry = MagicMock()
    registry.active_provider_ids.return_value = [3, 7]
    snapshots = {
        3: {"runtime": {"lanes": [{"lane_id": "a", "model": "org/gone"}, {"lane_id": "b", "model": "org/other"}]}},
        7: {"runtime": {"lanes": [{"lane_id": "c", "model": " org/gone "}, {"model": "org/gone"}]}},
    }
    registry.peek_runtime_snapshot.side_effect = snapshots.get
    monkeypatch.setattr(internal_mod._main, "_logosnode_registry", registry)
    deleted = []

    async def delete_lane(provider_id, lane_id, expected_model=None):
        # The worker unloads a lane only while it still serves the deleted model.
        assert expected_model == "org/gone"
        deleted.append((provider_id, lane_id))
        if lane_id == "c":
            raise RuntimeError("worker went away")
        return {"status": "ok"}

    monkeypatch.setattr(internal_mod, "_delete_lane", delete_lane)

    # One lane that cannot be stopped does not keep the others from being stopped.
    assert await internal_mod._stop_model_lanes("org/gone") == 1
    assert deleted == [(3, "a"), (7, "c")]


@pytest.mark.asyncio
async def test_a_deleted_model_without_a_worker_registry_stops_nothing(monkeypatch):
    monkeypatch.setattr(internal_mod._main, "_logosnode_registry", None)
    assert await internal_mod._stop_model_lanes("org/gone") == 0


@pytest.mark.asyncio
async def test_a_lane_is_unloaded_only_while_it_still_serves_the_deleted_model(monkeypatch):
    from unittest.mock import AsyncMock

    dispatched = AsyncMock(return_value={"ok": True})
    monkeypatch.setattr(internal_mod, "_dispatch_logosnode_command", dispatched)
    monkeypatch.setattr(internal_mod._main, "_capacity_planner", None)

    await internal_mod._delete_lane(3, "lane-a", expected_model="org/gone")
    assert dispatched.await_args.kwargs["params"] == {"lane_id": "lane-a", "expected_model": "org/gone"}

    # An operator's unload of a lane names no model.
    await internal_mod._delete_lane(3, "lane-a")
    assert dispatched.await_args.kwargs["params"] == {"lane_id": "lane-a"}
