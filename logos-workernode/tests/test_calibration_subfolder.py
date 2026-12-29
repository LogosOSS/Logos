"""Probe a downloaded checkpoint while keeping the repository ID for inference."""

from unittest.mock import Mock

import pytest

from logos_worker_node import calibration
from logos_worker_node.node_config import plans_from_entries

TOKENIZER_FAILURE = "ValueError: Couldn't instantiate the backend tokenizer from one of:"
CUSTOM_TOKENIZER = (
    '{"tokenizer_class":"ExampleTokenizer","auto_map":{"AutoTokenizer":["custom.ExampleTokenizer",null]}}'
)


def test_model_config_cannot_set_the_resolved_snapshot_path():
    fields = {"model": "other/repo", "_model_path": "/some/other/checkpoint"}
    entry = {"model_name": "org/model", "capability": fields, "overrides": fields}
    assert plans_from_entries([entry], []) == [{"model": "org/model"}]


def test_probe_serves_the_selected_snapshot_as_the_original_model(monkeypatch, tmp_path):
    monkeypatch.setenv("HF_TOKEN", "worker-token")
    monkeypatch.setenv("HF_ENDPOINT", "https://hub.example.com")
    pin = "a" * 40
    folder = tmp_path / "snapshots" / pin / "bf16"
    (folder / "tokenizer").mkdir(parents=True)
    approval = [f"--revision={pin}", f"--code-revision={pin}", "--trust-remote-code"]
    plan = {
        "model": "org/model",
        "_model_path": str(folder),
        "env_overrides": {"HF_ENDPOINT": "https://alternate.example.com"},
        "extra_args": [*approval, "--tokenizer={model_path}/tokenizer"],
    }
    monkeypatch.setattr(calibration, "probe_attention_backend", lambda plan: "")
    monkeypatch.setattr(calibration, "_probe_process_groups", set())
    popen = Mock()
    monkeypatch.setattr(calibration.subprocess, "Popen", popen)

    _, cmd = calibration.spawn_vllm(plan, "vllm", "127.0.0.1", 19001, tmp_path / "probe.log", "1G")

    assert popen.call_args.args[0] == cmd
    assert "HF_TOKEN" not in popen.call_args.kwargs["env"]
    assert cmd[:3] == ["vllm", "serve", str(folder)]
    assert cmd[cmd.index("--served-model-name") + 1] == "org/model"
    assert cmd[-4:] == [*approval, f"--tokenizer={folder}/tokenizer"]


def test_probe_without_subfolder_serves_the_repository_directly(monkeypatch):
    monkeypatch.setattr(calibration, "probe_attention_backend", lambda plan: "")
    cmd = calibration._build_vllm_cmd({"model": "org/model"}, "vllm", "127.0.0.1", 19001, "1G")
    assert cmd[:3] == ["vllm", "serve", "org/model"]
    assert "--served-model-name" not in cmd


@pytest.mark.parametrize("custom", [True, False])
def test_tokenizer_failure_ends_the_kv_and_tensor_parallel_search(monkeypatch, tmp_path, custom):
    folder = tmp_path / "bf16"
    folder.mkdir()
    if custom:
        (folder / "tokenizer_config.json").write_text(CUSTOM_TOKENIZER)

    def failed_server(cmd, *, stdout, **kwargs):
        stdout.write(TOKENIZER_FAILURE + "\n")
        return Mock(pid=1234)

    popen = Mock(side_effect=failed_server)
    monkeypatch.setattr(calibration, "_kill_stale_vllm_workers", Mock())
    monkeypatch.setattr(calibration, "_probe_process_groups", set())
    monkeypatch.setattr(calibration, "_VRAM_SETTLE_S", 0)
    monkeypatch.setattr(calibration, "probe_attention_backend", lambda plan: "")
    monkeypatch.setattr(calibration, "sample_vram_mb", lambda indices: 0)
    monkeypatch.setattr(calibration, "query_gpu_vram", lambda indices: {i: {"total_mb": 24000} for i in indices})
    monkeypatch.setattr(calibration, "wait_ready", Mock(side_effect=RuntimeError("vLLM exited")))
    monkeypatch.setattr(calibration, "stop_vllm", Mock())
    monkeypatch.setattr(calibration.subprocess, "Popen", popen)
    result = calibration.calibrate_with_tp_escalation(
        {"model": "org/model", "_model_path": str(folder)},
        vllm_binary="vllm",
        port=19001,
        log_dir=tmp_path,
        sleep_level=0,
        ready_timeout_s=1,
        available_gpus=2,
    )
    popen.assert_called_once()
    assert "--trust-remote-code" not in popen.call_args.args[0]
    assert not result.success
    assert result.unsupported_reason == ("requires-trust-remote-code" if custom else None)
    assert result.retryable_fatal_reason == (None if custom else "tokenizer-initialization-failed")
    if not custom:
        assert not (tmp_path / "calibration_failed_commands.txt").exists()


def test_tokenizer_check_uses_only_the_pinned_cached_revision(tmp_path):
    pin = "b" * 40
    hub = tmp_path / "hub"
    folder = hub / "models--org--model" / "snapshots" / pin
    folder.mkdir(parents=True)
    (folder / "tokenizer_config.json").write_text(CUSTOM_TOKENIZER)
    plan = {"model": "org/model", "env_overrides": {"HF_HUB_CACHE": str(hub)}, "extra_args": ["--revision", pin]}
    verdict = calibration._classify_fatal_load_error(TOKENIZER_FAILURE, plan)
    assert verdict.reason_code == "requires-trust-remote-code"
    assert verdict.persist
    plan["extra_args"] = ["--revision=" + "c" * 40]
    assert calibration._classify_fatal_load_error(TOKENIZER_FAILURE, plan) is calibration.TOKENIZER_LOAD_ERROR


@pytest.mark.parametrize(
    "config",
    ["{", "null", "{}", '{"auto_map": []}', '{"tokenizer_class":"Other","auto_map":{"AutoTokenizer":["mod.T"]}}'],
)
def test_incomplete_tokenizer_metadata_does_not_prompt_for_code_approval(tmp_path, config):
    (tmp_path / "tokenizer_config.json").write_text(config)
    plan = {"model": "org/model", "_model_path": str(tmp_path)}
    assert calibration._classify_fatal_load_error(TOKENIZER_FAILURE, plan) is calibration.TOKENIZER_LOAD_ERROR


@pytest.mark.parametrize(
    "args",
    [
        ["--tokenizer", "org/other"],
        ["--tokenizer_mode=auto"],
        ["--tokenizer-revision=other"],
        ["--trust-remote-code", "--revision=" + "a" * 40, "--code-revision=" + "a" * 40],
        [],
    ],
)
def test_approved_or_alternative_tokenizer_does_not_prompt_for_code_approval(tmp_path, args):
    (tmp_path / "tokenizer_config.json").write_text(CUSTOM_TOKENIZER)
    if not args:
        (tmp_path / "tokenizer.json").write_text("{}")
    plan = {"model": "org/model", "_model_path": str(tmp_path), "extra_args": args}
    assert calibration._classify_fatal_load_error(TOKENIZER_FAILURE, plan) is calibration.TOKENIZER_LOAD_ERROR
