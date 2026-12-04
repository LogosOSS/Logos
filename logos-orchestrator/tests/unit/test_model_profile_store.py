"""Field ownership and resolution of the central model-profile store."""

from __future__ import annotations

import pytest

from logos.model_profile_store import (
    ProfileWriteCache,
    base_residency_agrees,
    calibration_snapshot,
    effective_profile,
    is_central_profile_payload,
    is_new_local_calibration,
    known_residency_source,
    material_profile,
    persistable_profile,
    profile_digest,
    profile_needs_calibration,
    reported_profile,
    shared_profiles_enabled,
    snapshot_is_metal,
)


def _row(**overrides):
    row = {
        "model_name": "org/model",
        "profile": {"base_residency_mb": 15000.0, "residency_source": "calibrated"},
        "sync_revision": 3,
        "calibration_key_hash": "H1",
        "cal_id": None,
        "cal_key_hash": None,
        "cal_source_provider_id": None,
        "cal_invalidated_at": None,
    }
    row.update(overrides)
    return row


def test_only_echoes_with_a_sync_revision_are_central():
    assert is_central_profile_payload({"m": {"sync_revision": 0}})
    assert not is_central_profile_payload({"m": {"base_residency_mb": 1.0}})
    assert not is_central_profile_payload({})


def test_persistable_profile_drops_sync_metadata_and_overrides():
    echoed = {
        "base_residency_mb": 15000.0,
        "max_context_length": 32768,
        "sync_revision": 4,
        "calibration_id": 7,
        "calibration_stale": False,
        "calibration_key_hash": "H1",
        "overridden_fields": ["max_context_length"],
    }
    assert persistable_profile(echoed) == {"base_residency_mb": 15000.0}


def test_reported_profile_keeps_overrides_but_drops_sync_metadata():
    echoed = {"max_context_length": 32768, "sync_revision": 1, "overridden_fields": ["max_context_length"]}
    assert reported_profile(echoed) == {"max_context_length": 32768}


def test_calibration_snapshot_keeps_only_calibration_fields():
    profile = {"base_residency_mb": 1.0, "host_ram_mb": 2.0, "calibration_unsupported": True}
    assert calibration_snapshot(profile) == {"base_residency_mb": 1.0}


def test_new_local_calibration_needs_key_and_no_snapshot_id():
    fresh = {
        "residency_source": "calibrated",
        "calibration_origin": "local",
        "calibration_key_hash": "H1",
        "last_measured_epoch": 1790000000.0,
    }
    assert is_new_local_calibration(fresh)
    assert not is_new_local_calibration({**fresh, "calibration_id": 3})
    assert not is_new_local_calibration({**fresh, "calibration_origin": "shared"})
    assert not is_new_local_calibration({**fresh, "calibration_key_hash": None})
    assert not is_new_local_calibration({**fresh, "residency_source": "override"})
    assert not is_new_local_calibration({**fresh, "last_measured_epoch": 0})


def test_effective_profile_without_calibration_is_the_stored_record():
    profile = effective_profile(1, _row())
    assert profile == {"base_residency_mb": 15000.0, "residency_source": "calibrated", "sync_revision": 3}


def test_runtime_identity_comes_from_the_bound_measurement_and_is_never_written_from_an_echo():
    measured = {"vllm_version": "0.34.0", "config_fingerprint": "rust-text-plan"}
    row = _row(
        cal_id=9,
        cal_key_hash="H1",
        cal_config_fingerprint="rust-text-plan",
        cal_vllm_version="0.34.0",
        profile={"config_fingerprint": "current-plan", "calibration_runtime": {"vllm_version": "from-echo"}},
    )
    effective = effective_profile(1, row)
    assert effective["calibration_runtime"] == measured
    assert "calibration_runtime" not in persistable_profile(effective)
    assert "calibration_runtime" not in calibration_snapshot(effective)
    for changed in (
        {"cal_id": None},
        {"cal_invalidated_at": "yesterday"},
        {"cal_vllm_version": ""},
        {"cal_config_fingerprint": None},
    ):
        assert "calibration_runtime" not in effective_profile(1, {**row, **changed})


def test_own_calibration_with_matching_key_is_local_and_fresh():
    profile = effective_profile(1, _row(cal_id=9, cal_key_hash="H1", cal_source_provider_id=1))
    assert profile["calibration_id"] == 9
    assert profile["calibration_origin"] == "local"
    assert profile["calibration_stale"] is False


def test_key_change_keeps_the_calibration_but_marks_it_stale():
    profile = effective_profile(
        1, _row(calibration_key_hash="H2", cal_id=9, cal_key_hash="H1", cal_source_provider_id=1)
    )
    assert profile["base_residency_mb"] == 15000.0
    assert profile["calibration_stale"] is True


def test_imported_calibration_is_legacy_and_stale():
    profile = effective_profile(1, _row(cal_id=9, cal_key_hash=None, cal_source_provider_id=1))
    assert profile["calibration_origin"] == "legacy"
    assert profile["calibration_stale"] is True


def test_calibration_from_another_node_is_shared():
    profile = effective_profile(1, _row(cal_id=9, cal_key_hash="H1", cal_source_provider_id=2))
    assert profile["calibration_origin"] == "shared"


def test_invalidated_calibration_adds_no_provenance():
    profile = effective_profile(1, _row(cal_id=9, cal_key_hash="H1", cal_invalidated_at="2026-09-30"))
    assert "calibration_id" not in profile


def test_base_residency_agreement_uses_five_percent():
    assert base_residency_agrees(15000.0, 15600.0) is True
    assert base_residency_agrees(15000.0, 16000.0) is False
    assert base_residency_agrees(None, 1.0) is None
    assert base_residency_agrees("0", 1.0) is None


def test_write_cache_skips_unchanged_digests_per_model():
    cache = ProfileWriteCache()
    digest = profile_digest(1, {"a": 1})
    assert not cache.unchanged(1, "m", digest)
    cache.remember(1, "m", digest)
    assert cache.unchanged(1, "m", digest)
    assert not cache.unchanged(1, "m", profile_digest(2, {"a": 1}))
    cache.remember(1, "other", digest)
    cache.forget(1, "m")
    assert not cache.unchanged(1, "m", digest)
    assert cache.unchanged(1, "other", digest)
    cache.forget(1)
    assert not cache.unchanged(1, "other", digest)


def test_material_profile_ignores_counters_and_float_jitter():
    one = {"loaded_vram_mb": 15100.31, "measurement_count": 4, "last_measured_epoch": 1.0, "engine": "vllm"}
    two = {"loaded_vram_mb": 15103.87, "measurement_count": 5, "last_measured_epoch": 2.0, "engine": "vllm"}
    assert material_profile(one) == material_profile(two) == {"loaded_vram_mb": 15100.0, "engine": "vllm"}
    assert material_profile({"loaded_vram_mb": 15300.0}) != material_profile(one)


def test_volatile_only_changes_wait_for_the_flush_interval():
    cache = ProfileWriteCache(flush_seconds=300.0)
    cache.remember(1, "m", "d1", "material", now=0.0)
    assert cache.unchanged(1, "m", "d1", now=10_000.0)
    assert cache.unchanged(1, "m", "d2", "material", now=299.0)
    assert not cache.unchanged(1, "m", "d2", "material", now=300.0)
    assert not cache.unchanged(1, "m", "d2", "other", now=1.0)
    assert not cache.unchanged(1, "m", "d2", now=1.0)


def test_a_write_overtaken_by_an_invalidation_is_not_remembered():
    cache = ProfileWriteCache()
    before = cache.generation(1, "m")
    cache.forget(1, "m")
    cache.remember(1, "m", "d", generation=before)
    assert not cache.unchanged(1, "m", "d")

    before = cache.generation(1, "m")
    cache.forget(1)
    cache.remember(1, "m", "d", generation=before)
    assert not cache.unchanged(1, "m", "d")

    cache.remember(1, "m", "d", generation=cache.generation(1, "m"))
    assert cache.unchanged(1, "m", "d")


def test_sharing_is_on_by_default_and_switchable(monkeypatch):
    monkeypatch.delenv("LOGOS_SHARED_PROFILES", raising=False)
    assert shared_profiles_enabled() is True
    for off in ("0", "false", "OFF", "no"):
        monkeypatch.setenv("LOGOS_SHARED_PROFILES", off)
        assert shared_profiles_enabled() is False
    monkeypatch.setenv("LOGOS_SHARED_PROFILES", "1")
    assert shared_profiles_enabled() is True


_CALIBRATED = {
    "base_residency_mb": 5000.0,
    "sleeping_residual_mb": 100.0,
    "sleep_l1_transient_host_ram_mb": 50.0,
    "residency_source": "calibrated",
    "kv_cache_to_max_model_len_pairs": [{"kv_mb": 1.0, "max_model_len": 2}],
}


def test_a_complete_calibration_needs_no_calibration():
    assert profile_needs_calibration(_CALIBRATED) is False


def test_every_missing_measurement_needs_calibration():
    assert profile_needs_calibration(None) is True
    assert profile_needs_calibration({**_CALIBRATED, "sleeping_residual_mb": None}) is True
    assert profile_needs_calibration({**_CALIBRATED, "kv_cache_to_max_model_len_pairs": None}) is True
    assert profile_needs_calibration({**_CALIBRATED, "calibration_stale": True}) is True
    assert profile_needs_calibration({**_CALIBRATED, "min_kv_cache_mb": 8.0, "max_kv_cache_mb": 8.0}) is True


@pytest.mark.parametrize("residency_source", [None, "hf", "override", "cached"])
def test_every_source_but_a_calibration_needs_calibration(residency_source):
    profile = {**_CALIBRATED, "residency_source": residency_source}
    assert profile_needs_calibration(profile) is True
    assert profile_needs_calibration({**profile, "calibration_unsupported": True}) is False


def test_a_model_that_cannot_sleep_is_judged_without_sleep_fields():
    profile = {**_CALIBRATED, "sleeping_residual_mb": None, "sleep_l1_transient_host_ram_mb": None}
    assert profile_needs_calibration({**profile, "sleep_mode_disabled": True}) is False


def test_an_unsupported_model_is_never_a_candidate():
    assert profile_needs_calibration({"calibration_unsupported": True}) is False


_RANGE_ONLY = {"min_kv_cache_mb": 1024.0, "max_kv_cache_mb": 4096.0, "config_fingerprint": "F1"}


def _measured_row(**extra):
    row = _row(cal_id=9, cal_key_hash="H1", calibration_key_hash="H1", cal_source_provider_id=1, **extra)
    row["profile"] = {**row["profile"], **_RANGE_ONLY}
    return row


def test_a_choice_beyond_the_measured_range_leaves_the_calibration_stale_although_the_key_matches():
    row = _measured_row(cfg_capability={"kv_cache_memory_bytes": "8G"}, cfg_overrides={}, config_fingerprint="F2")

    assert effective_profile(1, row)["calibration_stale"] is True
    # The worker echoes the profile again and asks for it: the verdict does not change.
    assert effective_profile(1, row)["calibration_stale"] is True


def test_a_choice_inside_the_range_or_without_a_choice_keeps_the_calibration_fresh():
    inside = _measured_row(cfg_capability={"kv_cache_memory_bytes": "2G"}, cfg_overrides={}, config_fingerprint="F2")
    assert effective_profile(1, inside)["calibration_stale"] is False
    assert effective_profile(1, _measured_row())["calibration_stale"] is False


def test_a_choice_in_overrides_counts_too():
    row = _measured_row(cfg_capability={}, cfg_overrides={"kv_cache_memory_bytes": "8G"}, config_fingerprint="F2")

    assert effective_profile(1, row)["calibration_stale"] is True


def test_a_tensor_parallel_size_that_was_not_measured_leaves_the_calibration_stale_although_the_key_matches():
    measured = {"tensor_parallel_size": 1, "calibrations_by_tp": [{"tp": 1, **_RANGE_ONLY}]}

    def row(size, fingerprint="F2"):
        row = _measured_row(
            cfg_capability={"tensor_parallel_size": size}, cfg_overrides={}, config_fingerprint=fingerprint
        )
        row["profile"] = {**row["profile"], **measured}
        return row

    # Choosing the measured size is what "Set placement" stores: the calibration stays fresh.
    assert effective_profile(1, row(1))["calibration_stale"] is False
    assert effective_profile(1, row(2))["calibration_stale"] is True
    # Measured under this very configuration: a repeat could not cover the choice either.
    assert effective_profile(1, row(2, "F1"))["calibration_stale"] is False


def test_a_calibration_measured_under_the_current_configuration_is_not_made_stale_again():
    row = _measured_row(cfg_capability={"kv_cache_memory_bytes": "8G"}, cfg_overrides={}, config_fingerprint="F1")

    assert effective_profile(1, row)["calibration_stale"] is False


def test_a_live_edit_to_an_out_of_range_cache_is_seen_once_the_worker_reports_its_new_fingerprint():
    """The 2 GB the calibration was measured under, then 8 GB against a calibrated maximum of 4 GB."""
    config = {"cfg_capability": {"kv_cache_memory_bytes": "8G"}, "cfg_overrides": {}}

    before_report = _measured_row(config_fingerprint="F1", **config)
    after_report = _measured_row(config_fingerprint="F2", **config)

    # Logos still holds the fingerprint of the configuration the calibration was measured under.
    assert effective_profile(1, before_report)["calibration_stale"] is False
    # The next status of the worker carries the fingerprint of the edited configuration.
    assert effective_profile(1, after_report)["calibration_stale"] is True


def test_a_metal_calibration_is_complete_without_pairs_or_sleep():
    profile = {"base_residency_mb": 16680.0, "residency_source": "calibrated"}
    assert profile_needs_calibration(profile, metal=True) is False
    assert profile_needs_calibration(profile) is True


def test_a_snapshot_carries_the_measured_base_under_an_operator_override():
    echoed = {
        "residency_source": "calibrated",
        "base_residency_mb": 7500.0,
        "calibrated_footprint_mb": 9000.0,
        "overridden_fields": ["base_residency_mb"],
    }
    snapshot = calibration_snapshot(persistable_profile(echoed))
    assert snapshot["base_residency_mb"] == 9000.0


def test_snapshot_is_metal_reads_the_device_mode():
    assert snapshot_is_metal({"runtime": {"devices": {"mode": "metal"}}}) is True
    assert snapshot_is_metal({"runtime": {"devices": {"mode": "cuda"}}}) is False
    assert snapshot_is_metal(None) is False


def test_a_restored_profile_regains_the_measured_base_once_the_override_is_gone():
    echoed = {
        "residency_source": "calibrated",
        "base_residency_mb": 7500.0,
        "calibrated_footprint_mb": 9000.0,
        "overridden_fields": ["base_residency_mb"],
    }
    stored = persistable_profile(echoed)
    assert "base_residency_mb" not in stored

    restored = effective_profile(1, {"profile": stored, "sync_revision": 4})

    assert restored["base_residency_mb"] == 9000.0
    assert restored["residency_source"] == "calibrated"


def test_only_a_known_source_is_stored():
    assert known_residency_source("calibrated") == "calibrated"
    assert known_residency_source("hf") == "hf"
    for label in ("override", "cached", "measured", "", None, ["calibrated"], {"source": "hf"}):
        assert known_residency_source(label) is None
    assert persistable_profile({"residency_source": "cached"})["residency_source"] is None
    assert persistable_profile({"residency_source": "hf"})["residency_source"] == "hf"
    assert persistable_profile({"residency_source": ["hf"]})["residency_source"] is None
    assert persistable_profile({"residency_source": {"a": 1}})["residency_source"] is None


def test_a_recalibration_under_an_override_replaces_an_older_stored_base():
    stored = {"residency_source": "calibrated", "base_residency_mb": 6000.0, "calibrated_footprint_mb": 9000.0}

    restored = effective_profile(1, {"profile": stored, "sync_revision": 5})

    assert restored["base_residency_mb"] == 9000.0
