"""The /internal/maintenance endpoints behind the statistics page's maintenance status."""

from __future__ import annotations

from unittest.mock import AsyncMock, MagicMock

import pytest
from fastapi import HTTPException

from logos.dbutils.dbrequest import (
    InternalReleaseCalibrationClaimRequest,
    InternalReleaseRecoveryRequest,
    ReleaseNodeMaintenanceRequest,
)
from logos.logosnode_registry import MaintenanceBusyError
from logos.routers import internal as module


def _request(authorization: str = "Bearer secret") -> MagicMock:
    request = MagicMock()
    request.headers.get = lambda key, default="": authorization if key == "authorization" else default
    return request


@pytest.fixture
def coordinator(monkeypatch):
    service = MagicMock()
    service.lane_restore = None
    monkeypatch.setattr(module, "_INTERNAL_SECRET", "secret")
    monkeypatch.setattr(module._main, "_maintenance_coordinator", service)
    monkeypatch.setattr(module, "_resolve_provider_name", lambda pid: f"worker-{pid}")
    return service


@pytest.mark.parametrize("secret, status", [(None, 403), ("secret", 401)])
async def test_both_endpoints_require_the_internal_secret(coordinator, monkeypatch, secret, status):
    monkeypatch.setattr(module, "_INTERNAL_SECRET", secret)
    body = InternalReleaseCalibrationClaimRequest(provider_id=1, claim_token="t")
    with pytest.raises(HTTPException) as exc:
        await module.internal_maintenance_status(_request("Bearer wrong"))
    assert exc.value.status_code == status
    with pytest.raises(HTTPException) as exc:
        await module.internal_release_calibration_claim(body, _request("Bearer wrong"))
    assert exc.value.status_code == status
    with pytest.raises(HTTPException) as exc:
        await module.internal_release_recovery(
            InternalReleaseRecoveryRequest(model_provider_id=31), _request("Bearer wrong")
        )
    assert exc.value.status_code == status
    coordinator.release_claim.assert_not_called()
    coordinator.release_recovery.assert_not_called()


async def test_status_fills_in_missing_provider_names(coordinator):
    coordinator.slot_status.return_value = {
        "limit": 1,
        "free": False,
        "calibrations": [{"provider_id": 3, "provider_name": None}],
        "benchmarks": [{"job_id": 7, "provider_id": 4, "provider_name": "named"}],
        "recoveries": [],
    }
    status = await module.internal_maintenance_status(_request())
    assert status["calibrations"][0]["provider_name"] == "worker-3"
    assert status["benchmarks"][0]["provider_name"] == "named"


async def test_status_without_coordinator_is_unavailable(coordinator, monkeypatch):
    monkeypatch.setattr(module._main, "_maintenance_coordinator", None)
    with pytest.raises(HTTPException) as exc:
        await module.internal_maintenance_status(_request())
    assert exc.value.status_code == 503


@pytest.mark.parametrize("error, status", [(LookupError("gone"), 404), (MaintenanceBusyError("live"), 409)])
async def test_release_maps_refusals_to_http_errors(coordinator, error, status):
    coordinator.release_claim = AsyncMock(side_effect=error)
    with pytest.raises(HTTPException) as exc:
        await module.internal_release_calibration_claim(
            InternalReleaseCalibrationClaimRequest(provider_id=1, claim_token="t"), _request()
        )
    assert exc.value.status_code == status


async def test_release_reports_whether_the_worker_confirmed(coordinator):
    coordinator.release_claim = AsyncMock(return_value={"released": True, "forced": True})
    result = await module.internal_release_calibration_claim(
        InternalReleaseCalibrationClaimRequest(provider_id=1, claim_token="t"), _request()
    )
    coordinator.release_claim.assert_awaited_once_with(1, "t")
    assert result["forced"] is True
    assert result["provider_id"] == 1
    assert "without confirmation" in result["message"]


@pytest.mark.parametrize("error, status", [(LookupError("gone"), 404), (MaintenanceBusyError("running"), 409)])
async def test_recovery_release_maps_refusals_to_http_errors(coordinator, error, status):
    coordinator.release_recovery = AsyncMock(side_effect=error)
    with pytest.raises(HTTPException) as exc:
        await module.internal_release_recovery(InternalReleaseRecoveryRequest(model_provider_id=31), _request())
    assert exc.value.status_code == status
    assert exc.value.detail == str(error)


@pytest.mark.parametrize("force", [False, True])
async def test_recovery_release_passes_force_through(coordinator, force):
    coordinator.release_recovery = AsyncMock(return_value={"released": True, "forced": force})
    result = await module.internal_release_recovery(
        InternalReleaseRecoveryRequest(model_provider_id=31, force=force), _request()
    )
    coordinator.release_recovery.assert_awaited_once_with(31, force)
    assert result["forced"] is force
    assert result["model_provider_id"] == 31


async def test_recovery_release_without_coordinator_is_unavailable(coordinator, monkeypatch):
    monkeypatch.setattr(module._main, "_maintenance_coordinator", None)
    with pytest.raises(HTTPException) as exc:
        await module.internal_release_recovery(InternalReleaseRecoveryRequest(model_provider_id=31), _request())
    assert exc.value.status_code == 503


async def test_node_release_requires_internal_secret(coordinator, monkeypatch):
    service = MagicMock()
    monkeypatch.setattr(module._main, "_node_maintenance", service)
    with pytest.raises(HTTPException) as exc:
        await module.internal_release_node_maintenance(
            ReleaseNodeMaintenanceRequest(provider_id=1, deployment_id="d1"), _request("Bearer wrong")
        )
    assert exc.value.status_code == 401
    service.admin_release.assert_not_called()


async def test_status_includes_node_leases(coordinator, monkeypatch):
    service = MagicMock()
    service.admin_status.return_value = [{"provider_id": 1, "deployment_id": "d1"}]
    monkeypatch.setattr(module._main, "_node_maintenance", service)
    coordinator.slot_status.return_value = {"calibrations": [], "benchmarks": [], "recoveries": []}
    assert (await module.internal_maintenance_status(_request()))[
        "node_maintenance"
    ] == service.admin_status.return_value


@pytest.mark.parametrize("error, status", [(LookupError("gone"), 404), (MaintenanceBusyError("changed"), 409)])
async def test_node_release_maps_refusals(coordinator, monkeypatch, error, status):
    service = MagicMock()
    service.admin_release.side_effect = error
    monkeypatch.setattr(module._main, "_node_maintenance", service)
    with pytest.raises(HTTPException) as exc:
        await module.internal_release_node_maintenance(
            ReleaseNodeMaintenanceRequest(provider_id=1, deployment_id="d1"), _request()
        )
    assert exc.value.status_code == status


async def test_node_release_forwards_selected_identity(coordinator, monkeypatch):
    service = MagicMock()
    service.admin_release.return_value = {"released": True}
    monkeypatch.setattr(module._main, "_node_maintenance", service)
    result = await module.internal_release_node_maintenance(
        ReleaseNodeMaintenanceRequest(provider_id=1, deployment_id="d1"), _request()
    )
    assert result == {"released": True}
    service.admin_release.assert_called_once_with(1, "d1")


@pytest.fixture
def lane_restore(coordinator):
    coordinator.lane_restore = MagicMock()
    coordinator.lane_restore.status = AsyncMock(return_value=[{"lane_id": "a"}])
    coordinator.lane_restore.retry = AsyncMock(return_value=True)
    coordinator.lane_restore.dismiss = AsyncMock(return_value=1)
    return coordinator.lane_restore


async def test_status_lists_the_lanes_still_to_come_back(coordinator, lane_restore):
    coordinator.slot_status.return_value = {"calibrations": [], "benchmarks": [], "recoveries": []}
    status = await module.internal_maintenance_status(_request())
    assert status["lane_restores"] == [{"lane_id": "a"}]


async def test_retry_and_dismiss_reach_the_restore_service(lane_restore):
    body = module.InternalLaneRestoreRequest(provider_id=3, lane_id="a")
    assert (await module.internal_retry_lane_restore(body, _request()))["retrying"] is True
    assert (await module.internal_dismiss_lane_restore(body, _request()))["dismissed"] is True
    lane_restore.retry.assert_awaited_once_with(3, "a")
    lane_restore.dismiss.assert_awaited_once_with(3, "a")


async def test_retry_and_dismiss_of_a_lane_that_is_gone_answer_404(lane_restore):
    lane_restore.retry.return_value = False
    lane_restore.dismiss.return_value = 0
    body = module.InternalLaneRestoreRequest(provider_id=3, lane_id="a")
    for call in (module.internal_retry_lane_restore, module.internal_dismiss_lane_restore):
        with pytest.raises(HTTPException) as exc:
            await call(body, _request())
        assert exc.value.status_code == 404


async def test_retry_and_dismiss_need_the_secret_and_the_service(coordinator, monkeypatch):
    body = module.InternalLaneRestoreRequest(provider_id=3, lane_id="a")
    for call in (module.internal_retry_lane_restore, module.internal_dismiss_lane_restore):
        with pytest.raises(HTTPException) as exc:
            await call(body, _request("Bearer wrong"))
        assert exc.value.status_code == 401
        coordinator.lane_restore = None
        with pytest.raises(HTTPException) as exc:
            await call(body, _request())
        assert exc.value.status_code == 503


async def test_a_dismissal_the_planner_cannot_record_answers_409_and_keeps_the_lane(lane_restore):
    from logos.capacity.capacity_planner import RestoreRecordError

    lane_restore.dismiss.side_effect = RestoreRecordError("the record could not be updated")
    body = module.InternalLaneRestoreRequest(provider_id=3, lane_id="a")

    with pytest.raises(HTTPException) as exc:
        await module.internal_dismiss_lane_restore(body, _request())

    assert exc.value.status_code == 409
