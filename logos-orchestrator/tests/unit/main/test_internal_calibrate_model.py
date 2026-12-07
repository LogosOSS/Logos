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


def _snapshot_with_reason(reason):
    return {
        "first_status_received": True,
        "configured_models": ["org/a"],
        "runtime": {
            "model_profiles": {"org/a": {"calibration_unsupported": True, "calibration_unsupported_reason": reason}}
        },
    }


def _retry_ignoring_vram():
    return internal_mod.internal_logosnode_retry_calibration(
        InternalRetryCalibrationRequest(provider_id=1, model="org/a", ignore_vram_precheck=True), _request()
    )


@pytest.mark.asyncio
async def test_retry_can_ignore_a_vram_verdict_and_tells_the_worker_which_model(monkeypatch):
    registry, cleared, _ = _retry_node(monkeypatch, snap=_snapshot_with_reason("insufficient-vram-for-weights"))

    result = await _retry_ignoring_vram()

    assert cleared == [(1, "org/a")]
    assert result["models"] == ["org/a"]
    params = registry.send_command.call_args.kwargs["params"]
    assert params["models"] == ["org/a"] and params["ignore_vram_precheck"] == ["org/a"]


@pytest.mark.asyncio
async def test_a_plain_retry_never_asks_the_worker_to_ignore_the_vram_verdict(monkeypatch):
    registry, _, _ = _retry_node(monkeypatch, snap=_snapshot_with_reason("insufficient-vram-for-weights"))

    await _retry()

    assert "ignore_vram_precheck" not in registry.send_command.call_args.kwargs["params"]


@pytest.mark.asyncio
@pytest.mark.parametrize("reason", ["unsupported-architecture", None])
async def test_ignoring_a_verdict_that_is_not_about_vram_clears_and_starts_nothing(monkeypatch, reason):
    registry, cleared, push = _retry_node(monkeypatch, snap=_snapshot_with_reason(reason))

    response = await _retry_ignoring_vram()

    assert response.status_code == 409
    assert cleared == []
    push.assert_not_awaited()
    registry.send_command.assert_not_called()
