"""Calibration keys decide whether a stored calibration still applies here."""

from __future__ import annotations

import json

import pytest

from logos_worker_node.models import AppConfig, DeviceInfo
from logos_worker_node.profile_fingerprint import (
    calibration_keys,
    compute_calibration_key,
    key_hash,
    plan_hash,
    slice_gpu_counts,
)


@pytest.fixture(autouse=True)
def _cuda(monkeypatch):
    monkeypatch.setenv("LOGOS_WORKER_BACKEND", "cuda")


def _gpu(index: int, name: str = "NVIDIA RTX A4000", memory_mb: float = 16376.0) -> DeviceInfo:
    return DeviceInfo(
        device_id=f"gpu{index}",
        name=name,
        memory_total_mb=memory_mb,
        extra={"index": index, "compute_capability": "8.6"},
    )


def _key(plan: dict, devices: list[DeviceInfo], vllm_version: str = "0.30.0", cfg: AppConfig | None = None) -> str:
    return key_hash(compute_calibration_key(cfg or AppConfig(), plan, devices, vllm_version))


def test_the_key_is_deterministic():
    plan = {"model": "org/m", "dtype": "auto", "extra_args": ["--a", "1"]}
    assert _key(plan, [_gpu(0), _gpu(1)]) == _key(dict(plan), [_gpu(0), _gpu(1)])


def test_awake_host_ram_refreshes_older_cuda_calibrations_only(monkeypatch):
    plan = {"model": "org/model"}
    cuda = compute_calibration_key(AppConfig(), plan, [_gpu(0)], "0.30.0")
    assert key_hash(cuda) != key_hash({**cuda, "schema": 1})
    monkeypatch.setenv("LOGOS_WORKER_BACKEND", "metal")
    assert compute_calibration_key(AppConfig(), plan, [_gpu(0)], "0.30.0")["schema"] == 1


def test_node_layout_and_bookkeeping_do_not_change_the_plan_hash():
    base = {"model": "org/m", "dtype": "auto"}
    assert plan_hash(base) == plan_hash({**base, "gpu_devices": "0,1", "_detected_model_kind": "chat"})
    assert plan_hash(base) == plan_hash({**base, "model": "org/other"})


def test_the_choice_inside_the_measured_range_is_not_part_of_the_cuda_plan_hash():
    base = {"model": "org/m", "dtype": "auto"}
    assert plan_hash(base) == plan_hash({**base, "kv_cache_memory_bytes": "8G", "max_model_len": 4096})


def test_metal_measures_one_point_so_its_context_length_stays_in_the_hash():
    base = {"model": "org/m", "dtype": "auto"}

    assert plan_hash({**base, "max_model_len": 4096}, metal=True) != plan_hash(
        {**base, "max_model_len": 8192}, metal=True
    )
    assert plan_hash({**base, "max_model_len": 4096}, metal=True) != plan_hash(base, metal=True)
    # The KV cache size still is a choice, not a condition of the measurement.
    assert plan_hash({**base, "kv_cache_memory_bytes": "8G"}, metal=True) == plan_hash(base, metal=True)


def test_the_metal_key_follows_the_context_length_and_the_cuda_key_does_not(monkeypatch):
    plan = {"model": "org/m"}
    cuda = (_key(plan, [_gpu(0)]), _key({**plan, "max_model_len": 8192}, [_gpu(0)]))
    assert cuda[0] == cuda[1]

    monkeypatch.setenv("LOGOS_WORKER_BACKEND", "metal")
    assert _key(plan, [_gpu(0)]) != _key({**plan, "max_model_len": 8192}, [_gpu(0)])


@pytest.mark.parametrize(
    "change",
    [
        {"extra_args": ["--hf-overrides", "{}"]},
        {"kv_cache_dtype": "fp8"},
        {"calibration_kv_cache_memory_bytes": "6G"},
        {"speculative_config": "{}"},
    ],
)
def test_every_configured_serving_option_changes_the_key(change):
    plan = {"model": "org/m"}
    assert _key(plan, [_gpu(0)]) != _key({**plan, **change}, [_gpu(0)])


def test_vllm_version_gpu_class_and_memory_change_the_key():
    plan = {"model": "org/m"}
    reference = _key(plan, [_gpu(0)])
    assert reference != _key(plan, [_gpu(0)], vllm_version="0.31.0")
    assert reference != _key(plan, [_gpu(0, name="NVIDIA A100")])
    assert reference != _key(plan, [_gpu(0, memory_mb=24564.0)])


def test_backend_changes_the_key(monkeypatch):
    plan = {"model": "org/m"}
    cuda = _key(plan, [_gpu(0)])
    monkeypatch.setenv("LOGOS_WORKER_BACKEND", "metal")
    assert cuda != _key(plan, [_gpu(0)])


def test_gpu_count_is_left_out_so_tp_stays_comparable():
    plan = {"model": "org/m"}
    assert _key(plan, [_gpu(0), _gpu(1)]) == _key(plan, [_gpu(0), _gpu(1), _gpu(2), _gpu(3)])


def test_every_gpu_counts_for_an_unpinned_plan():
    """Calibration prefers idle GPUs, so a probe may run on GPU 2; replacing
    it with another class must mark the calibration stale."""
    plan = {"model": "org/m"}
    assert _key(plan, [_gpu(0), _gpu(1), _gpu(2)]) != _key(plan, [_gpu(0), _gpu(1), _gpu(2, name="Other GPU")])


def test_only_the_pinned_gpus_count_for_a_pinned_plan():
    plan = {"model": "org/m", "gpu_devices": "0,1"}
    assert _key(plan, [_gpu(0), _gpu(1), _gpu(2)]) == _key(plan, [_gpu(0), _gpu(1), _gpu(2, name="Other GPU")])
    assert _key(plan, [_gpu(0), _gpu(1), _gpu(2)]) != _key(plan, [_gpu(0), _gpu(1, name="Other GPU"), _gpu(2)])


def test_models_without_a_plan_get_a_bare_key():
    keys = calibration_keys(AppConfig(), [{"model": "org/a", "dtype": "half"}], ["org/a", "org/b"], [_gpu(0)], "0.30.0")
    assert set(keys) == {"org/a", "org/b"}
    assert keys["org/a"]["plan_hash"] != keys["org/b"]["plan_hash"]


def test_unknown_vllm_version_is_probed_again(monkeypatch):
    from logos_worker_node import profile_fingerprint, sharded_checkpoint

    answers = iter(["", "0.30.0", "0.31.0"])
    monkeypatch.setattr(profile_fingerprint, "_vllm_versions", {})
    monkeypatch.setattr(sharded_checkpoint, "resolve_vllm_version", lambda binary: next(answers))

    assert profile_fingerprint.cached_vllm_version("vllm") == ""
    assert profile_fingerprint.cached_vllm_version("vllm") == "0.30.0"
    assert profile_fingerprint.cached_vllm_version("vllm") == "0.30.0"


def test_metal_engine_settings_change_the_key(monkeypatch):
    monkeypatch.setenv("LOGOS_WORKER_BACKEND", "metal")
    plan = {"model": "org/m"}
    reference = _key(plan, [_gpu(0)])
    for change in ({"memory_fraction": 0.5}, {"use_paged_attention": False}, {"env_overrides": {"VLLM_METAL_X": "1"}}):
        cfg = AppConfig.model_validate({"engines": {"metal": change}})
        assert _key(plan, [_gpu(0)], cfg=cfg) != reference
    secret = AppConfig.model_validate({"engines": {"metal": {"env_overrides": {"HF_TOKEN": "hf_secret123"}}}})
    assert "hf_secret123" not in json.dumps(compute_calibration_key(secret, plan, [_gpu(0)], "0"))


def test_cuda_keys_carry_no_metal_settings():
    cfg = AppConfig.model_validate({"engines": {"metal": {"memory_fraction": 0.5}}})
    assert _key({"model": "org/m"}, [_gpu(0)], cfg=cfg) == _key({"model": "org/m"}, [_gpu(0)])


def test_metal_versions_come_from_the_metal_binary(monkeypatch, tmp_path):
    from logos_worker_node.profile_fingerprint import serving_vllm_binary

    binary = tmp_path / "vllm"
    binary.write_text("#!/bin/sh\n")
    binary.chmod(0o755)
    cfg = AppConfig.model_validate({"engines": {"metal": {"vllm_binary": str(binary)}}})
    assert serving_vllm_binary(cfg, "vllm") == "vllm"
    monkeypatch.setenv("LOGOS_WORKER_BACKEND", "metal")
    assert serving_vllm_binary(cfg, "vllm") == str(binary)


def test_a_worker_wide_vllm_flag_changes_the_key(tmp_path):
    import yaml

    from logos_worker_node.calibration import plans_from_config

    def _keyed(global_args):
        path = tmp_path / "config.yml"
        path.write_text(
            yaml.safe_dump(
                {"logos": {"capabilities_models": ["org/m"]}, "engines": {"vllm": {"global_extra_args": global_args}}}
            )
        )
        return _key(plans_from_config(path)[0], [_gpu(0)])

    assert _keyed([]) != _keyed(["--kv-cache-dtype", "fp8"])


def test_the_slice_size_is_the_gpus_a_plan_may_use():
    devices = [_gpu(0), _gpu(1), _gpu(2)]
    plans = [{"model": "org/pinned", "gpu_devices": "0,1"}]
    assert slice_gpu_counts(plans, ["org/pinned", "org/free"], devices) == {"org/pinned": 2, "org/free": 3}


def test_the_choice_inside_the_measured_range_does_not_change_the_validity_key():
    base = {"model": "org/m", "dtype": "auto"}
    chosen = {**base, "kv_cache_memory_bytes": "8G", "max_model_len": 32768, "tensor_parallel_size": 2}

    assert plan_hash(base) == plan_hash(chosen)
    assert _key(base, [_gpu(0), _gpu(1)]) == _key(chosen, [_gpu(0), _gpu(1)])


@pytest.mark.parametrize(
    "change",
    [
        {"quantization": "awq"},
        {"extra_args": ["--x"]},
        {"calibration_kv_cache_memory_bytes": "4G"},
    ],
)
def test_what_shapes_a_measurement_changes_the_validity_key(change):
    base = {"model": "org/m", "tensor_parallel_size": 2}

    assert plan_hash(base) != plan_hash({**base, **change})


def test_placing_a_model_does_not_change_the_key_it_was_measured_under():
    # What "Set placement" stores next to the settings the model was measured with: TP, KV cache and context.
    measured = {"model": "org/m", "quantization": "awq", "enforce_eager": True, "extra_args": ["--x"]}
    placed = {**measured, "tensor_parallel_size": 1, "kv_cache_memory_bytes": "4G", "max_model_len": 16384}

    assert plan_hash(measured) == plan_hash(placed)
    assert _key(measured, [_gpu(0)]) == _key(placed, [_gpu(0)])


def test_the_fingerprint_follows_every_configured_value_and_ignores_layout():
    from logos_worker_node.profile_fingerprint import config_fingerprint

    base = {"model": "org/m", "tensor_parallel_size": 2}

    assert config_fingerprint(base) != config_fingerprint({**base, "tensor_parallel_size": 4})
    assert config_fingerprint(base) != config_fingerprint({**base, "kv_cache_memory_bytes": "8G"})
    assert config_fingerprint(base) != config_fingerprint({**base, "max_model_len": 4096})
    assert config_fingerprint(base) == config_fingerprint({**base, "gpu_devices": "0,1", "_bookkeeping": 1})


def test_a_calibration_plan_measures_the_full_range_unless_pinned_for_calibration():
    from logos_worker_node.profile_fingerprint import calibration_plan

    plan = {
        "model": "org/m",
        "kv_cache_memory_bytes": "8G",
        "max_model_len": 4096,
        "tensor_parallel_size": 2,
        "dtype": "auto",
    }

    # The tensor-parallel size is a choice too: the measurement tries every size that works.
    assert calibration_plan(plan) == {"model": "org/m", "dtype": "auto"}
    assert calibration_plan(plan, keep_tensor_parallel=True) == {
        "model": "org/m",
        "dtype": "auto",
        "tensor_parallel_size": 2,
    }
    pinned = calibration_plan({**plan, "calibration_kv_cache_memory_bytes": "4G"})
    assert pinned == {"model": "org/m", "dtype": "auto", "kv_cache_memory_bytes": "4G"}


def test_node_fingerprints_and_selections_follow_the_configured_models():
    from logos_worker_node.models import LogosConfig
    from logos_worker_node.profile_fingerprint import node_config_fingerprints, node_selections

    cfg = AppConfig(logos=LogosConfig(configured_models=["org/a", "org/b", "org/c"]))
    plans = [
        {"model": "org/a", "kv_cache_memory_bytes": "4G", "max_model_len": 8192, "tensor_parallel_size": 2},
        {"model": "org/b", "kv_cache_memory_bytes": "bad"},
    ]

    prints = node_config_fingerprints(cfg, plans)
    assert set(prints) == {"org/a", "org/b", "org/c"}
    assert len(set(prints.values())) == 3
    assert node_selections(cfg, plans) == {
        "org/a": (4096.0, 8192, 2),
        "org/b": (None, None, None),
        "org/c": (None, None, None),
    }
