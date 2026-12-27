"""Calibration follows the worker's server selection for each model."""

import io
import json
import sys
from contextlib import ExitStack
from unittest.mock import patch

import pytest

from logos_worker_node import calibration, vllm_probe


@pytest.mark.parametrize("value", ["1", "TRUE", " yes ", "On"])
def test_global_auto_wraps_the_normal_probe_without_changing_its_arguments(tmp_path, monkeypatch, value):
    monkeypatch.setattr(calibration.sys, "platform", "linux")
    monkeypatch.delenv("LOGOS_VLLM_RUST_AUTO", raising=False)
    plan = {
        "model": "sample/model",
        "attention_backend": "TRITON_ATTN",
        "extra_args": ["--revision=release", "--host=0.0.0.0", "--no-language-model-only"],
        "env_overrides": {
            "VLLM_USE_RUST_FRONTEND": "1",
            "VLLM_MEDIA_URL_ALLOW_REDIRECTS": "1",
            "LOGOS_VLLM_RUST_AUTO": "0",
            "SAMPLE_SETTING": "preserved",
        },
    }
    args = (plan, "vllm", "127.0.0.1", 18080)
    python_cmd = calibration._build_vllm_cmd(*args, "1G")
    monkeypatch.setenv("LOGOS_VLLM_RUST_AUTO", value)
    with patch.object(calibration.subprocess, "Popen") as popen:
        _, cmd = calibration.spawn_vllm(*args, tmp_path / "probe.log", "1G")
    assert cmd == [sys.executable, "-m", "logos_worker_node.auto_serve", *python_cmd[1:]]
    assert "--no-language-model-only" in cmd and "--host=0.0.0.0" not in cmd
    env = popen.call_args.kwargs["env"]
    assert env["VLLM_USE_RUST_FRONTEND"] == "auto"
    assert env["VLLM_MEDIA_URL_ALLOW_REDIRECTS"] == "0"
    assert env["LOGOS_VLLM_RUST_AUTO"] == value
    assert env["SAMPLE_SETTING"] == "preserved"
    assert calibration._cmd_fingerprint(cmd) != calibration._cmd_fingerprint(python_cmd)


@pytest.mark.parametrize(("platform", "switch"), [("linux", None), ("linux", "off"), ("linux", "2"), ("darwin", "1")])
def test_per_model_and_inherited_values_cannot_force_rust(tmp_path, monkeypatch, platform, switch):
    monkeypatch.setattr(calibration.sys, "platform", platform)
    if switch is None:
        monkeypatch.delenv("LOGOS_VLLM_RUST_AUTO", raising=False)
    else:
        monkeypatch.setenv("LOGOS_VLLM_RUST_AUTO", switch)
    monkeypatch.setenv("VLLM_USE_RUST_FRONTEND", "1")
    plan = {
        "model": "sample/model",
        "attention_backend": "TRITON_ATTN",
        "env_overrides": {
            "VLLM_USE_RUST_FRONTEND": "1",
            "LOGOS_VLLM_RUST_AUTO": "1",
            "VLLM_MEDIA_URL_ALLOW_REDIRECTS": "1",
        },
    }
    with patch.object(calibration.subprocess, "Popen") as popen:
        _, cmd = calibration.spawn_vllm(plan, "vllm", "127.0.0.1", 18080, tmp_path / "probe.log", "1G")
    assert cmd[:3] == ["vllm", "serve", "sample/model"]
    assert "--language-model-only" not in cmd
    env = popen.call_args.kwargs["env"]
    assert env["VLLM_USE_RUST_FRONTEND"] == "0"
    assert env["VLLM_MEDIA_URL_ALLOW_REDIRECTS"] == "0"
    assert env.get("LOGOS_VLLM_RUST_AUTO") == switch


@pytest.mark.parametrize(
    ("status", "data"),
    [
        (200, {}),
        (200, {"version": "0.35.0"}),
        (200, {"version": "0.35.0", "rust_frontend_version": "0.36.0"}),
        (200, {"version": "0.36.0", "rust_frontend_version": "0.35.0"}),
        (200, {"version": "0.36.0", "rust_frontend_version": None}),
        (200, {"version": "0.36.0", "rust_frontend_version": ""}),
        (200, []),
        (503, {"version": "0.36.0"}),
    ],
)
def test_probe_rejects_mismatched_runtime(status, data):
    with (
        patch.object(calibration.metadata, "version", return_value="0.36.0"),
        patch.object(calibration, "_get", return_value=(status, data)),
        pytest.raises(RuntimeError, match="installed vLLM version"),
    ):
        calibration._verify_auto_probe("http://127.0.0.1:18080")


@pytest.mark.parametrize(
    ("server", "selected"),
    [({"version": "0.36.0"}, "python"), ({"version": "0.36.0", "rust_frontend_version": "0.36.0"}, "rust")],
)
def test_probe_accepts_selected_server_with_matching_versions(server, selected):
    with (
        patch.object(calibration.metadata, "version", return_value="0.36.0"),
        patch.object(calibration, "_get", return_value=(200, server)) as get,
    ):
        assert calibration._verify_auto_probe("http://127.0.0.1:18080") == selected
    get.assert_called_once_with("http://127.0.0.1:18080/version", timeout_s=5.0)


def test_probe_needs_local_version_metadata_before_querying_server():
    with (
        patch.object(calibration.metadata, "version", side_effect=calibration.metadata.PackageNotFoundError("vllm")),
        patch.object(calibration, "_get") as get,
        pytest.raises(RuntimeError, match="Cannot verify installed vLLM version"),
    ):
        calibration._verify_auto_probe("http://127.0.0.1:18080")
    get.assert_not_called()


@pytest.mark.parametrize(
    ("auto", "version", "expected", "success"),
    [
        (True, {"version": "0.36.0", "rust_frontend_version": "0.36.0"}, "rust", True),
        (True, {"version": "0.36.0"}, "python", True),
        (True, {"version": "0.36.0", "rust_frontend_version": "0.35.0"}, None, False),
        (False, None, None, True),
    ],
)
def test_go_probe_profile_records_only_the_verified_server(
    tmp_path, monkeypatch, capsys, auto, version, expected, success
):
    from test_calibration import _patch_calibration_infra

    monkeypatch.setattr(calibration.sys, "platform", "linux")
    monkeypatch.setenv("LOGOS_WORKER_BACKEND", "cuda")
    monkeypatch.setenv("LOGOS_VLLM_RUST_AUTO", "1" if auto else "0")
    plan = {"model": "sample/model", "tensor_parallel_size": 1, "calibration_kv_cache_memory_bytes": "4G"}
    monkeypatch.setattr(sys, "stdin", io.StringIO(json.dumps([plan, 0, False, str(tmp_path)])))
    with ExitStack() as stack:
        for p in _patch_calibration_infra().values():
            stack.enter_context(p)
        stack.enter_context(patch.object(vllm_probe.signal, "signal"))
        stack.enter_context(
            patch.object(calibration, "measure_process_tree_host_ram_mb", return_value=(0.0, "unknown"))
        )
        stack.enter_context(patch.object(calibration.metadata, "version", return_value="0.36.0"))
        request = stack.enter_context(patch.object(calibration, "_get", return_value=(200, version)))
        vllm_probe.main()
    payload = json.loads(capsys.readouterr().out)
    assert payload["result"]["success"] is success
    profile = payload["profile"]
    for record in [profile, *profile["calibrations_by_tp"]]:
        if expected is None:
            assert "vllm_api_server" not in record
        else:
            assert record["vllm_api_server"] == expected
    assert any(call.args[0].endswith("/version") for call in request.call_args_list) is auto
