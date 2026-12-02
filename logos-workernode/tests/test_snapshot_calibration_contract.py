import importlib.util
import json
from pathlib import Path
from unittest.mock import AsyncMock

import pytest

from logos_worker_node import main
from logos_worker_node.attached_engine import AttachedLaneManager
from logos_worker_node.calibration import _build_vllm_cmd
from logos_worker_node.config import _parse_kv_to_mb
from logos_worker_node.logos_bridge import LogosBridgeClient
from logos_worker_node.model_profiles import ModelProfileRegistry
from logos_worker_node.models import AppConfig
from logos_worker_node.node_config import entries_from_yaml, plans_from_app_config
from logos_worker_node.node_settings import settings_from_yaml


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "flags",
    [
        (),
        (
            "--max-model-len",
            "4096",
            "--kv-cache-memory-bytes=2G",
            "--gpu-memory-utilization=0.75",
            "--attention-config.backend=FLASH_ATTN",
            "--dtype=bfloat16",
            "--enforce-eager",
            "--seed",
            "42",
        ),
    ],
)
async def test_normal_worker_calibration_and_serving_pod_use_the_same_engine_plan(flags, monkeypatch, tmp_path):
    directory = Path(__file__).resolve().parents[1] / "deploy/snapshot"
    monkeypatch.syspath_prepend(str(directory))
    spec = importlib.util.spec_from_file_location("snapshot_operator", directory / "serve.py")
    operator = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(operator)
    config = operator.EngineConfig(
        "snapshot-test",
        "example-node",
        "example/engine@sha256:" + "1" * 64,
        "example/model",
        "a" * 40,
        "model-cache",
        flags,
    )
    normal = operator.calibration_config(config)
    normal_worker = AppConfig.model_validate(normal)
    assert normal_worker.attached_engine_port is None
    central_entries = entries_from_yaml(normal)
    central_settings = settings_from_yaml(normal)
    pod = operator.serving_pod(config, "digest", "example/worker@sha256:" + "2" * 64, "auth", "state", 17)
    engine, worker = pod["spec"]["containers"]
    mounted = tmp_path / "config.yml"
    mounted.write_text(worker["args"][0])
    monkeypatch.setattr(LogosBridgeClient, "resolve_config_path", staticmethod(lambda: mounted))
    sidecar = AppConfig.model_validate(json.loads(mounted.read_text()))
    bridge = AsyncMock()
    bridge.fetch_node_config.return_value = {"yaml_imported": True, "revision": 8, "entries": central_entries}
    bridge.fetch_node_settings.return_value = {"yaml_imported": True, "revision": 6, "settings": central_settings}
    await main._load_central_node_config(sidecar, bridge)
    await main._load_central_node_settings(sidecar, bridge)
    (plan,) = plans_from_app_config(sidecar)
    # A model's explicit budget must take precedence even when the calibrator's
    # fallback budget is different. Only the bind address changes between deployments.
    measured = _build_vllm_cmd(plan, "vllm", "127.0.0.1", 8000, "7G")
    measured[measured.index("--host") + 1] = "0.0.0.0"
    assert measured == engine["command"] + engine["args"]
    assert (
        measured[measured.index("--revision") + 1]
        == measured[measured.index("--tokenizer-revision") + 1]
        == config.revision
    )
    assert sidecar.static_lanes[0].vllm_config.max_num_seqs == sidecar.static_lanes[0].num_parallel == 1

    profiles = ModelProfileRegistry()
    observed = {
        "residency_source": "calibrated",
        "base_residency_mb": 2400,
        "calibration_id": 17,
        "enforce_eager_at_calibration": plan["enforce_eager"],
        "calibrated_kv_mb": _parse_kv_to_mb(plan["kv_cache_memory_bytes"]),
        "tensor_parallel_size": 1,
        "calibration_max_model_len": 4096,
    }
    manager = AttachedLaneManager(sidecar, profiles)
    profiles.replace_from_sync({config.model: observed})
    manager.engine.context_length = 4096
    assert manager.calibrated()
    for revision, change in enumerate(
        (
            {"calibrated_kv_mb": 512},
            {"tensor_parallel_size": 2},
            {"calibration_max_num_seqs": 2},
            {"enforce_eager_at_calibration": not plan["enforce_eager"]},
            {"calibration_max_model_len": 2048},
        ),
        1,
    ):
        profiles.replace_from_sync({config.model: {**observed, **change, "sync_revision": revision}})
        assert not manager.calibrated(), change
