"""Probe a downloaded checkpoint while keeping the repository ID for inference."""

from unittest.mock import Mock

from logos_worker_node import calibration
from logos_worker_node.node_config import plans_from_entries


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
