from __future__ import annotations

import asyncio
import json
from unittest.mock import MagicMock

import pytest
from fastapi import HTTPException

import logos as main_mod
from logos.routers import internal as internal_mod


def _make_request(authorization: str = "") -> MagicMock:
    request = MagicMock()
    request.headers.get = lambda key, default="": authorization if key == "authorization" else default
    return request


def _payload(provider_id: int = 1, lane: dict | None = None):
    return main_mod.InternalAddLaneRequest(
        provider_id=provider_id,
        lane={"model": "org/model-a"} if lane is None else lane,
    )


def _planner(rejection: str | None = None, admission: str | None = None) -> MagicMock:
    planner = MagicMock()
    planner.manual_load_rejection_reason.return_value = rejection
    planner.manual_load_admission_rejection.return_value = admission

    async def _load(provider_id: int, model_name: str) -> bool:
        return True

    planner.load_lane_manually = MagicMock(side_effect=_load)
    return planner


@pytest.mark.asyncio
async def test_returns_403_when_secret_not_configured(monkeypatch):
    monkeypatch.setattr(internal_mod, "_INTERNAL_SECRET", None)
    with pytest.raises(HTTPException) as exc_info:
        await internal_mod.internal_logosnode_add_lane(_payload(), _make_request("Bearer secret"))
    assert exc_info.value.status_code == 403


@pytest.mark.asyncio
async def test_returns_401_when_secret_is_wrong(monkeypatch):
    monkeypatch.setattr(internal_mod, "_INTERNAL_SECRET", "correct-secret")
    with pytest.raises(HTTPException) as exc_info:
        await internal_mod.internal_logosnode_add_lane(_payload(), _make_request("Bearer wrong-secret"))
    assert exc_info.value.status_code == 401


@pytest.mark.asyncio
async def test_rejects_lane_without_model(monkeypatch):
    monkeypatch.setattr(internal_mod, "_INTERNAL_SECRET", "correct-secret")
    monkeypatch.setattr(main_mod, "_capacity_planner", _planner())
    with pytest.raises(HTTPException) as exc_info:
        await internal_mod.internal_logosnode_add_lane(
            _payload(lane={"model": "  "}), _make_request("Bearer correct-secret")
        )
    assert exc_info.value.status_code == 400


@pytest.mark.asyncio
async def test_returns_503_when_planner_is_not_ready(monkeypatch):
    monkeypatch.setattr(internal_mod, "_INTERNAL_SECRET", "correct-secret")
    monkeypatch.setattr(main_mod, "_capacity_planner", None)
    with pytest.raises(HTTPException) as exc_info:
        await internal_mod.internal_logosnode_add_lane(_payload(), _make_request("Bearer correct-secret"))
    assert exc_info.value.status_code == 503


@pytest.mark.asyncio
async def test_returns_409_while_the_provider_is_calibrating(monkeypatch):
    """A lane placed during calibration takes the VRAM the probes need.

    The planner excludes calibrating providers from its own cycle; a manual load
    must be refused for the same reason, and refused synchronously so the
    operator sees why.
    """
    monkeypatch.setattr(internal_mod, "_INTERNAL_SECRET", "correct-secret")
    planner = _planner(rejection="Provider is calibrating; its VRAM is reserved for the calibration probes.")
    monkeypatch.setattr(main_mod, "_capacity_planner", planner)

    with pytest.raises(HTTPException) as exc_info:
        await internal_mod.internal_logosnode_add_lane(_payload(provider_id=7), _make_request("Bearer correct-secret"))

    assert exc_info.value.status_code == 409
    assert "calibrating" in exc_info.value.detail
    planner.load_lane_manually.assert_not_called()


@pytest.mark.asyncio
async def test_returns_409_when_a_load_of_the_model_is_already_in_flight(monkeypatch):
    """Admission is atomic: the check-and-claim happens before the 202, so a
    second click — or a load the planner is already bringing up — is refused
    where the operator can read it, instead of becoming a 202 whose
    background task no-ops later. The refused click must also leave the
    recorded outcome untouched: resetting it to "running" would strand the
    UI's poll with no task left to settle it.
    """
    monkeypatch.setattr(internal_mod, "_INTERNAL_SECRET", "correct-secret")
    planner = _planner(admission="A load of this model is already in flight on this worker")
    monkeypatch.setattr(main_mod, "_capacity_planner", planner)

    with pytest.raises(HTTPException) as exc_info:
        await internal_mod.internal_logosnode_add_lane(_payload(provider_id=7), _make_request("Bearer correct-secret"))

    assert exc_info.value.status_code == 409
    assert "in flight" in exc_info.value.detail
    planner.load_lane_manually.assert_not_called()
    planner.record_manual_load_outcome.assert_not_called()


@pytest.mark.asyncio
async def test_accepts_and_loads_through_the_planner(monkeypatch):
    """The load runs on the planner's path, in the background.

    Dispatching add_lane straight to the worker would skip the profile lookup,
    the VRAM reservation and the desired-lane bookkeeping — without the last of
    those, the next apply_lanes reconcile removes the lane again. And a load
    takes minutes, so the request must not wait for it.
    """
    monkeypatch.setattr(internal_mod, "_INTERNAL_SECRET", "correct-secret")
    planner = _planner()
    monkeypatch.setattr(main_mod, "_capacity_planner", planner)

    response = await internal_mod.internal_logosnode_add_lane(
        _payload(provider_id=7), _make_request("Bearer correct-secret")
    )

    # 202, not 200 — the lane is only scheduled at this point, not loaded.
    assert response.status_code == 202
    assert json.loads(response.body) == {"status": "accepted", "model": "org/model-a", "provider_id": 7}
    planner.load_lane_manually.assert_called_once_with(7, "org/model-a")
    # The model must reach the sync gate too, or an uncalibrated model would
    # only be caught inside the background task, with nobody left to tell.
    planner.manual_load_rejection_reason.assert_called_once_with(7, "org/model-a")
    # Let the scheduled task run so it does not outlive the test.
    await asyncio.sleep(0)


@pytest.mark.asyncio
async def test_returns_409_without_a_capacity_snapshot(monkeypatch):
    """No snapshot means the executor cannot check whether the lane fits.

    Its fallback is an unconditional VRAM reservation, so the load would be
    placed blind; request-time cold loads refuse for the same reason.
    """
    monkeypatch.setattr(internal_mod, "_INTERNAL_SECRET", "correct-secret")
    planner = _planner(rejection="No capacity information for this provider yet; its free VRAM is unknown.")
    monkeypatch.setattr(main_mod, "_capacity_planner", planner)

    with pytest.raises(HTTPException) as exc_info:
        await internal_mod.internal_logosnode_add_lane(_payload(provider_id=7), _make_request("Bearer correct-secret"))

    assert exc_info.value.status_code == 409
    planner.load_lane_manually.assert_not_called()


@pytest.mark.asyncio
async def test_add_lane_has_no_dispatch_timeout_entry(monkeypatch):
    """add_lane no longer goes through _dispatch_logosnode_command.

    Its 180 s budget was below the planner's own 1800 s lane-load timeout, so a
    large model reported failure while the worker was still loading it.
    """
    assert "add_lane" not in main_mod._LOGOSNODE_CMD_TIMEOUTS


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("value", "configured", "calibrated_context", "status"),
    [
        (8192, {}, 131072, 202),
        (8192, {"max_model_len": 131072}, 131072, 202),
        (8192, {"max_model_len": 32768}, 131072, 409),
        (8192, {"kv_cache_memory_bytes": "53G"}, 131072, 409),
        (8192, {}, None, 422),
        (True, {}, 131072, 422),
        (0, {}, 131072, 422),
        ("8192", {}, 131072, 422),
    ],
)
async def test_explicit_manual_kv_is_calibrated_and_respects_worker_overrides(
    monkeypatch, value, configured, calibrated_context, status
):
    monkeypatch.setattr(internal_mod, "_INTERNAL_SECRET", "correct-secret")
    model = "org/model-a"
    monkeypatch.setattr(
        internal_mod, "_load_node_config", lambda _: {"entries": [{"model_name": model, "overrides": configured}]}
    )
    planner = _planner()
    planner.manual_kv_context.return_value = calibrated_context

    async def _load(provider_id, model_name, *, kv_cache_mib):
        return True

    planner.load_lane_manually = MagicMock(side_effect=_load)
    monkeypatch.setattr(main_mod, "_capacity_planner", planner)
    payload = _payload(provider_id=7, lane={"model": model, "kv_cache_mib": value})
    request = _make_request("Bearer correct-secret")

    if status == 202:
        response = await internal_mod.internal_logosnode_add_lane(payload, request)
        assert response.status_code == 202
        planner.load_lane_manually.assert_called_once_with(7, model, kv_cache_mib=8192)
        await asyncio.sleep(0)
    else:
        with pytest.raises(HTTPException) as exc_info:
            await internal_mod.internal_logosnode_add_lane(payload, request)
        assert exc_info.value.status_code == status
        planner.load_lane_manually.assert_not_called()


@pytest.mark.asyncio
async def test_manual_lane_preview_uses_planner_and_honors_fixed_worker_setting(monkeypatch):
    monkeypatch.setattr(internal_mod, "_INTERNAL_SECRET", "correct-secret")
    monkeypatch.setattr(internal_mod, "_load_node_config", lambda provider_id: {})
    monkeypatch.setattr(
        internal_mod,
        "_gather_insights",
        lambda *_: {
            "models": [
                {"model_name": "org/model-a", "configured_kv": None, "configured_context": None},
                {"model_name": "org/model-pinned", "configured_kv": "8g", "configured_context": 8192},
            ]
        },
    )
    planner = _planner()
    planner.manual_lane_default.return_value = {"kv_cache_memory_bytes": "8G", "max_model_len": 16384}
    monkeypatch.setattr(main_mod, "_capacity_planner", planner)
    request = _make_request("Bearer correct-secret")

    async def preview(model):
        data = internal_mod.InternalNodeConfigInsightsRequest(provider_id=1, lane_model=model)
        return (await internal_mod.internal_logosnode_node_config_insights(data, request))["models"]

    first, other = await preview("org/model-a")
    assert first["manual_lane_default_kv_bytes"] == 8 * 1024**3
    assert first["manual_lane_default_context"] == 16384
    assert "manual_lane_default_kv_bytes" not in other
    planner.manual_lane_default.assert_called_once_with(1, "org/model-a")

    _, pinned = await preview("org/model-pinned")
    assert pinned["manual_lane_default_kv_bytes"] == 8 * 1024**3
    assert pinned["manual_lane_default_context"] == 8192
