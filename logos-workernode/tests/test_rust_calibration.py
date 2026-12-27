"""Calibration must measure the same text server the worker starts."""

from unittest.mock import patch

import pytest

from logos_worker_node import calibration


@pytest.mark.parametrize("selection", [None, "0", "1"])
def test_text_server_selected_by_model_only(tmp_path, monkeypatch, selection):
    monkeypatch.setenv("VLLM_USE_RUST_FRONTEND", "1")
    plan = {"model": "sample/model", "attention_backend": "TRITON_ATTN"}
    if selection is not None:
        plan["env_overrides"] = {"VLLM_USE_RUST_FRONTEND": selection}
    with patch.object(calibration.subprocess, "Popen") as popen:
        _, cmd = calibration.spawn_vllm(plan, "vllm", "127.0.0.1", 18080, tmp_path / "probe.log", "1G")
    env = popen.call_args.kwargs["env"]
    assert env["VLLM_USE_RUST_FRONTEND"] == (selection or "0")
    assert env["VLLM_MEDIA_URL_ALLOW_REDIRECTS"] == (selection or "0")
    if selection == "1":
        assert cmd[-3:] == ["--language-model-only", "--allowed-media-domains", "logos-media-disabled.invalid"]
    else:
        assert "--language-model-only" not in cmd


@pytest.mark.parametrize("value", ["unexpected", 1, True])
def test_invalid_text_server_selection_rejected(value):
    with pytest.raises(ValueError, match="VLLM_USE_RUST_FRONTEND"):
        calibration._rust_text_probe({"env_overrides": {"VLLM_USE_RUST_FRONTEND": value}})


@pytest.mark.parametrize(
    ("status", "data"),
    [
        (200, {"version": "0.36.0"}),
        (200, {"version": "0.35.0", "rust_frontend_version": "0.36.0"}),
        (200, {"version": "0.36.0", "rust_frontend_version": "0.35.0"}),
        (200, []),
        (503, {}),
    ],
)
def test_probe_rejects_mismatched_runtime(status, data):
    with (
        patch.object(calibration.metadata, "version", return_value="0.36.0"),
        patch.object(calibration, "_get", return_value=(status, data)),
        pytest.raises(RuntimeError, match="matching Rust"),
    ):
        calibration._verify_rust_probe("http://127.0.0.1:18080")


def test_probe_verifies_both_versions():
    response = {"version": "0.36.0", "rust_frontend_version": "0.36.0"}
    with (
        patch.object(calibration.metadata, "version", return_value="0.36.0"),
        patch.object(calibration, "_get", return_value=(200, response)) as get,
    ):
        calibration._verify_rust_probe("http://127.0.0.1:18080")
    get.assert_called_once_with("http://127.0.0.1:18080/version", timeout_s=5.0)


@pytest.mark.parametrize(
    "flag", ["--port=9090", "--uds", "--config", "--no_language_model_only", "--allowed-media", "--"]
)
def test_probe_disallows_server_overrides(flag):
    plan = {
        "model": "sample/model",
        "env_overrides": {"VLLM_USE_RUST_FRONTEND": "1"},
        "attention_backend": "TRITON_ATTN",
        "extra_args": [flag],
    }
    with pytest.raises(ValueError, match="managed Rust text lane"):
        calibration._build_vllm_cmd(plan, "vllm", "127.0.0.1", 18080, "1G")


def test_probe_needs_local_version_metadata_before_querying_server():
    with (
        patch.object(calibration.metadata, "version", side_effect=calibration.metadata.PackageNotFoundError("vllm")),
        patch.object(calibration, "_get") as get,
        pytest.raises(RuntimeError, match="Cannot verify installed vLLM version"),
    ):
        calibration._verify_rust_probe("http://127.0.0.1:18080")
    get.assert_not_called()
