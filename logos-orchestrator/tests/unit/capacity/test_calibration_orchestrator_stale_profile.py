"""A stale calibration keeps serving but is picked for re-calibration."""

from __future__ import annotations

from dataclasses import replace
from unittest.mock import MagicMock

import pytest

from logos.capacity.calibration_orchestrator import CalibrationOrchestrator
from logos.sdi.models import ModelProfile


def _calibrated(stale: bool | None) -> ModelProfile:
    return ModelProfile(
        model_name="org/model",
        base_residency_mb=15000.0,
        sleeping_residual_mb=600.0,
        sleep_l1_transient_host_ram_mb=100.0,
        residency_source="calibrated",
        kv_cache_to_max_model_len_pairs=[{"kv_mb": 4096.0, "max_model_len": 32768}],
        calibration_stale=stale,
    )


def _orch(profile: ModelProfile) -> CalibrationOrchestrator:
    orch = CalibrationOrchestrator.__new__(CalibrationOrchestrator)
    registry = MagicMock()
    registry.peek_runtime_snapshot.return_value = {"runtime": {"devices": {"mode": "nvidia"}}}
    facade = MagicMock()
    facade.get_configured_models.return_value = ["org/model"]
    facade.get_model_profiles.return_value = {"org/model": profile}
    orch._registry = registry
    orch._facade = facade
    return orch


def test_fresh_calibration_needs_nothing():
    assert _orch(_calibrated(False))._provider_has_uncalibrated_models(1) is False
    assert _orch(_calibrated(None))._provider_has_uncalibrated_models(1) is False


def test_stale_calibration_is_recalibrated():
    assert _orch(_calibrated(True))._provider_has_uncalibrated_models(1) is True


@pytest.mark.parametrize(
    ("change", "needs_calibration"),
    [
        ({}, False),
        ({"calibration_stale": True}, True),
        ({"sleep_l1_transient_host_ram_mb": None}, True),
        ({"kv_cache_to_max_model_len_pairs": []}, True),
        ({"fixed_calibration_context": None}, True),
        ({"fixed_calibration_context": 8192}, True),
        ({"calibrated_kv_mb": 2048}, True),
        ({"kv_cache_to_max_model_len_pairs": [{"kv_mb": 2048, "max_model_len": 32768}]}, True),
    ],
)
def test_maintenance_checks_the_measurement_for_a_single_kv_budget(change, needs_calibration):
    fixed = replace(
        _calibrated(False),
        min_kv_cache_mb=4096,
        max_kv_cache_mb=4096,
        calibrated_kv_mb=4096,
        fixed_calibration_context=32768,
    )
    assert _orch(replace(fixed, **change))._provider_has_uncalibrated_models(1) is needs_calibration


def test_stale_marker_survives_serialization():
    assert _calibrated(True).to_dict()["calibration_stale"] is True
    assert _calibrated(None).to_dict()["calibration_stale"] is None
