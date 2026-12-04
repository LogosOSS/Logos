import importlib.util
import json
import sys
from pathlib import Path
from types import ModuleType, SimpleNamespace
from unittest.mock import AsyncMock, Mock, patch
from urllib.parse import urlsplit

import pytest

from logos_worker_node import calibration, main
from logos_worker_node.attached_engine import AttachedLaneManager
from logos_worker_node.calibration import (
    _calibration_server_matches,
    calibrate_model,
    result_to_profile_dict,
    wait_sleep_state,
)
from logos_worker_node.config import _parse_kv_to_mb
from logos_worker_node.logos_bridge import LogosBridgeClient
from logos_worker_node.model_profiles import ModelProfileRegistry
from logos_worker_node.models import AppConfig
from logos_worker_node.node_config import apply_node_config, entries_from_yaml, plans_from_app_config
from logos_worker_node.node_settings import settings_from_yaml
from logos_worker_node.profile_fingerprint import compute_calibration_key, config_fingerprint


@pytest.fixture
def calibration_engine(monkeypatch, tmp_path):
    commands = []
    sleeping = False
    served_context = 0
    versions = {}
    startup_error = ""
    model_card = None

    def popen(cmd, *, stdout, env, **kwargs):
        nonlocal served_context, versions
        commands.append(cmd)
        context = cmd[cmd.index("--max-model-len") + 1]
        kv_mb = _parse_kv_to_mb(cmd[cmd.index("--kv-cache-memory-bytes") + 1])
        served_context = int(kv_mb * 4) if context == "auto" else int(context)
        versions = {"version": "0.34.0"}
        if env.get("VLLM_USE_RUST_FRONTEND") == "1":
            versions["rust_frontend_version"] = versions["version"]
        if startup_error:
            stdout.write(startup_error + "\n")
            return Mock(pid=999999, poll=Mock(return_value=1))
        stdout.write(f"Maximum concurrency for {served_context:,} tokens per request: 1.00x\n")
        return Mock(pid=999999, poll=Mock(return_value=None))

    def post(url, **kwargs):
        nonlocal sleeping
        path = urlsplit(url).path
        if path in {"/sleep", "/wake_up"}:
            sleeping = path == "/sleep"
        else:
            assert path == "/v1/completions" and not sleeping
        return 200, {}

    def get(url, **kwargs):
        responses = {
            "/health": {},
            "/version": versions,
            "/openapi.json": {"paths": {"/v1/completions": {}}},
            "/v1/models": {
                "data": [
                    model_card if model_card is not None else {"id": "example/model", "max_model_len": served_context}
                ]
            },
            "/is_sleeping": {"is_sleeping": sleeping},
        }
        return 200, responses[urlsplit(url).path]

    monkeypatch.delenv("VLLM_USE_RUST_FRONTEND", raising=False)
    monkeypatch.setattr("logos_worker_node.node_health.check_gpu", lambda indices: Mock(state="ok"))
    monkeypatch.setattr(calibration, "subprocess", Mock(wraps=calibration.subprocess, Popen=popen))
    monkeypatch.setattr(calibration, "_probe_process_groups", set())
    monkeypatch.setattr(calibration, "_kill_stale_vllm_workers", lambda: None)
    monkeypatch.setattr(calibration, "stop_vllm", lambda proc: None)
    monkeypatch.setattr(calibration, "sample_vram_mb", Mock(side_effect=[100, 5500, 300, 300]))
    monkeypatch.setattr(
        calibration,
        "query_gpu_vram",
        lambda indices: {gpu: {"total_mb": 8192, "used_mb": 100} for gpu in indices or [0]},
    )
    monkeypatch.setattr(calibration, "_sample_host_ram_available_mb", lambda: 16384)
    monkeypatch.setattr(calibration, "_get", get)
    monkeypatch.setattr(calibration, "_post", post)
    monkeypatch.setattr(calibration.time, "sleep", lambda seconds: None)
    monkeypatch.setattr("logos_worker_node.profile_fingerprint.cached_vllm_version", lambda binary: "0.34.0")

    def measure(plan, *, available_gpus=None, error="", reported_model=None):
        nonlocal startup_error, model_card
        startup_error = error
        model_card = reported_model
        kwargs = dict(vllm_binary="vllm", port=8000, log_dir=tmp_path, sleep_level=1, ready_timeout_s=1)
        if available_gpus is None:
            result = calibrate_model(plan, **kwargs)
        else:
            result = calibration.calibrate_with_tp_escalation(plan, available_gpus=available_gpus, **kwargs)
        return result, commands, served_context

    return measure


def _central_profile(worker, plan, result, entry):
    model = plan["model"]
    local = ModelProfileRegistry()
    key = compute_calibration_key(worker, plan, [], "0.34.0")
    local.set_calibration_keys({model: key}, {model: config_fingerprint(plan)})
    local.apply_calibration_result(model, result_to_profile_dict(result))
    reported = local.get_all_profiles()[model]

    # Import the actual store and its node configuration code without starting
    # the orchestrator application through logos/__init__.py in the worker suite.
    package = ModuleType("logos")
    package.__path__ = [str(Path(__file__).resolve().parents[2] / "logos-orchestrator" / "src" / "logos")]
    with patch.dict(sys.modules, logos=package):
        from logos.model_profile_store import (
            calibration_snapshot,
            effective_profile,
            persistable_profile,
            profile_needs_calibration,
        )
        from logos.node_config import entry_errors

        assert entry_errors([SimpleNamespace(**entry)]) == []
        stored = persistable_profile(reported)
        snapshot = calibration_snapshot(stored)
        assert snapshot["fixed_calibration_context"] == result.max_model_len
        effective = effective_profile(
            1,
            {
                "profile": stored,
                "cfg_capability": entry["capability"],
                "cfg_overrides": entry["overrides"],
                "config_fingerprint": reported["config_fingerprint"],
                "calibration_key_hash": reported["calibration_key_hash"],
                "cal_id": 17,
                "cal_source_provider_id": 1,
                "cal_key_hash": reported["calibration_key_hash"],
                "cal_config_fingerprint": snapshot["config_fingerprint"],
                "cal_vllm_version": reported["calibration_key"]["vllm_version"],
            },
        )
        assert not profile_needs_calibration(effective)
        return effective


def test_ordinary_lane_context_and_kv_selection_still_allow_range_calibration(calibration_engine):
    result, commands, _ = calibration_engine(
        {"model": "example/model", "tensor_parallel_size": 1, "kv_cache_memory_bytes": "2G", "max_model_len": 4096}
    )
    assert result.success, result.error
    contexts = {cmd[cmd.index("--max-model-len") + 1] for cmd in commands}
    budgets = {_parse_kv_to_mb(cmd[cmd.index("--kv-cache-memory-bytes") + 1]) for cmd in commands}
    assert contexts == {"auto"}
    assert min(budgets) == result.min_kv_cache_mb < 2048 < result.max_kv_cache_mb == max(budgets)
    assert result.max_model_len > 4096
    profiles = ModelProfileRegistry()
    profiles.replace_from_sync({result.model: {"fixed_calibration_context": 4096}})
    profiles.apply_calibration_result(result.model, result_to_profile_dict(result))
    assert profiles.get_profile(result.model).fixed_calibration_context is None


@pytest.mark.parametrize(("available_gpus", "tp"), [(1, 2), (2, 1), (1, 1)])
def test_scheduled_fixed_calibration_rejects_alternative_engine_launches(calibration_engine, available_gpus, tp):
    plan = {
        "model": "example/model",
        "tensor_parallel_size": tp,
        "calibration_kv_cache_memory_bytes": "2G",
        "calibration_fixed_max_model_len": 4096,
    }
    error = (
        "ValueError: The repository for example/model contains custom code which must be executed to "
        "correctly load the model. Please pass the argument `trust_remote_code=True`."
    )
    result, commands, _ = calibration_engine(plan, available_gpus=available_gpus, error=error)
    assert not result.success
    if available_gpus == tp == 1:
        (cmd,) = commands
        assert "--trust-remote-code" not in cmd
        assert result.retryable_fatal_reason == "requires-trust-remote-code"
    else:
        assert commands == []


def test_scheduled_fixed_calibration_uses_one_pinned_gpu_on_a_multi_gpu_worker(calibration_engine):
    plan = {
        "model": "example/model",
        "gpu_devices": "1",
        "tensor_parallel_size": 1,
        "calibration_kv_cache_memory_bytes": "2G",
        "calibration_fixed_max_model_len": 4096,
    }
    result, commands, served_context = calibration_engine(plan, available_gpus=2)
    assert result.success, result.error
    (cmd,) = commands
    assert cmd[cmd.index("--tensor-parallel-size") + 1] == "1"
    assert result.gpu_devices == "1" and result.max_model_len == served_context == 4096


@pytest.mark.parametrize(
    ("selected_context", "model_card"),
    [(4096, {"id": "example/model", "max_model_len": 2048}), (0, {"id": "another/model", "max_model_len": 8192})],
)
def test_fixed_calibration_needs_the_expected_context_from_the_served_model(
    calibration_engine, selected_context, model_card
):
    result, _, _ = calibration_engine(
        {
            "model": "example/model",
            "calibration_kv_cache_memory_bytes": "2G",
            "calibration_fixed_max_model_len": selected_context,
        },
        reported_model=model_card,
    )
    assert not result.success


@pytest.mark.asyncio
@pytest.mark.parametrize("api_server", ["rust", "python"])
@pytest.mark.parametrize(
    "flags",
    [
        ("--kv-cache-memory-bytes=2G",),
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
async def test_normal_worker_calibration_and_serving_pod_use_the_same_engine_plan(
    flags, api_server, monkeypatch, tmp_path, capsys, calibration_engine
):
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
        api_server,
    )
    args = ["calibration-config", "--context", "snapshot-test", "--api-server", api_server, "--node", config.node_name]
    for field in ("namespace", "image", "model", "revision", "cache_claim"):
        args.extend(["--" + field.replace("_", "-"), getattr(config, field)])
    args.extend("--engine-arg=" + flag for flag in flags)
    assert operator.main(args) == 0
    normal = json.loads(capsys.readouterr().out)
    normal_worker = AppConfig.model_validate(normal)
    assert normal_worker.attached_engine_port is None
    central_entries = entries_from_yaml(normal)
    apply_node_config(normal_worker, central_entries, 8)
    (normal_plan,) = plans_from_app_config(normal_worker)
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
    result, commands, served_context = calibration_engine(normal_plan, available_gpus=1)
    assert result.success, result.error
    assert result.min_kv_cache_mb == result.max_kv_cache_mb == 2048
    (measured,) = commands
    assert served_context == (4096 if "--max-model-len" in flags else 8192)
    # Only the bind address changes between the calibration and serving deployments.
    measured = measured.copy()
    measured[measured.index("--host") + 1] = "0.0.0.0"
    assert measured == engine["command"] + engine["args"]
    assert (
        measured[measured.index("--revision") + 1]
        == measured[measured.index("--tokenizer-revision") + 1]
        == config.revision
    )
    assert sidecar.static_lanes[0].vllm_config.max_num_seqs == sidecar.static_lanes[0].num_parallel == 1

    profiles = ModelProfileRegistry()
    observed = _central_profile(normal_worker, normal_plan, result, central_entries[0])
    assert observed["calibrated_kv_mb"] == 2048
    assert observed["calibration_max_model_len"] == served_context
    assert observed["calibration_max_num_seqs"] == 1
    assert observed["fixed_calibration_context"] == served_context
    session_profiles = ModelProfileRegistry()
    state = SimpleNamespace(config=normal_worker, model_profiles=session_profiles)
    calibration_worker = LogosBridgeClient(SimpleNamespace(state=state), normal_worker.logos)
    for revision, change in enumerate(
        (
            {},
            {"calibration_stale": True},
            {"kv_cache_to_max_model_len_pairs": []},
            {"sleeping_residual_mb": None},
            {"fixed_calibration_context": None},
            {"fixed_calibration_context": served_context + 1},
        ),
        1,
    ):
        session_profiles.replace_from_sync({config.model: {**observed, **change, "sync_revision": revision}})
        assert calibration_worker._list_uncalibrated_models() == ([config.model] if change else [])
    manager = AttachedLaneManager(sidecar, profiles)
    if api_server == "rust":
        runtime = observed["calibration_runtime"]
        python_plan = dict(normal_plan)
        python_plan.pop("env_overrides")
        python_plan["extra_args"] = [arg for arg in normal_plan["extra_args"] if arg != "--language-model-only"]
        for mismatch in (
            None,
            {**runtime, "config_fingerprint": config_fingerprint(python_plan)},
            {**runtime, "vllm_version": "0.34.1"},
        ):
            profiles.replace_from_sync({config.model: {**observed, "calibration_runtime": mismatch}})
            assert not manager.calibrated()
    profiles.replace_from_sync({config.model: observed})
    manager.engine.context_length = served_context
    assert manager.calibrated()
    assert "calibration_runtime" not in profiles.get_all_profiles()[config.model]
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
    if api_server == "rust":
        sidecar.logos.node_entries[0]["overrides"]["extra_args"] = ["--language-model-only"]
        with pytest.raises(ValueError, match="matching central calibration plan"):
            AttachedLaneManager(sidecar, profiles)


@pytest.mark.parametrize(("target", "malformed"), [(False, {}), (True, {"is_sleeping": "false"})])
def test_sleep_poll_waits_for_an_explicit_engine_state(target, malformed):
    with (
        patch("logos_worker_node.calibration._get", side_effect=[(200, malformed), (200, {"is_sleeping": target})]),
        patch("logos_worker_node.calibration.time.sleep") as pause,
    ):
        wait_sleep_state("http://127.0.0.1:8000", target, 5)
        pause.assert_called_once()


@pytest.mark.parametrize(
    ("metadata", "matches"),
    [
        ({"version": "0.34.0", "rust_frontend_version": "0.34.0"}, True),
        ({"version": "0.34.0"}, False),
        ({"version": "0.34.0", "rust_frontend_version": "0.1.0"}, False),
        ({"version": "0.35.0", "rust_frontend_version": "0.35.0"}, False),
    ],
)
def test_rust_calibration_checks_live_builds_against_serving_interpreter(metadata, matches):
    with (
        patch("logos_worker_node.profile_fingerprint.cached_vllm_version", return_value="0.34.0"),
        patch("logos_worker_node.calibration._get", return_value=(200, metadata)) as request,
    ):
        base_url = "http://127.0.0.1:8000"
        assert _calibration_server_matches({}, base_url, "vllm")
        request.assert_not_called()
        rust = {"env_overrides": {"VLLM_USE_RUST_FRONTEND": "1"}}
        assert _calibration_server_matches(rust, base_url, "vllm") is matches
        request.assert_called_once_with(f"{base_url}/version", timeout_s=5.0)
