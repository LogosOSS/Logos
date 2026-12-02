"""ModelExpress admission, per-lane listeners and capability checks."""

import json
import socket
import subprocess
import sys
from types import SimpleNamespace
from unittest.mock import Mock, patch

import pytest

from logos_worker_node import _model_express_probe as probe
from logos_worker_node import model_express as mx

REV = "a" * 40


@pytest.mark.parametrize("address", ["", "metadata.example:8001", "[fd00::1]:8001"])
def test_accepts_endpoint(address):
    assert mx.validate_server_address(address) == address


@pytest.mark.parametrize(
    "address", ["http://metadata:8001", "metadata", "metadata:0", "metadata:65536", "user@metadata:8001"]
)
def test_rejects_malformed_endpoint(address):
    with pytest.raises(ValueError):
        mx.validate_server_address(address)


@pytest.mark.parametrize(
    "args",
    [
        ["--revision", REV],
        ["--revision=" + REV, "--code_revision", REV, "--tokenizer-revision=" + REV],
    ],
)
def test_revision_is_pinned(args):
    assert mx.matches_pinned_revision(args, REV)


@pytest.mark.parametrize(
    "args",
    [
        [],
        ["--revision", "main"],
        ["--revision"],
        ["--revision", REV, "--revision=main"],
        ["--revision", REV, "--tokenizer_revision=main"],
        ["--revision", REV, "--code_revision", "main"],
        ["--revision", REV, "--tokenizer_revis", "main"],
        ["--revision", REV, "--rev", "main"],
        ["--revision", REV, "--hf-overrides", "{}"],
        ["--revision", REV, "other"],
    ],
)
def test_rejects_unpinned_or_ambiguous_revision(args):
    assert not mx.matches_pinned_revision(args, REV)


def test_dedicated_port_range():
    metadata = Mock()
    grpc = Mock()
    first = Mock()
    first.__enter__ = Mock(return_value=metadata)
    first.__exit__ = Mock(return_value=False)
    second = Mock()
    second.__enter__ = Mock(return_value=grpc)
    second.__exit__ = Mock(return_value=False)
    with patch.object(socket, "socket", side_effect=[first, second]):
        assert mx._peer_ports(11437, 11436, 11499, 22000) == (22002, 22003)
    metadata.bind.assert_called_once_with(("", 22002))
    grpc.bind.assert_called_once_with(("", 22003))
    for params in [(11435, 11436, 11499, 22000), (11437, 11436, 11499, 11436), (11437, 11436, 11499, 65534)]:
        with pytest.raises(ValueError):
            mx._peer_ports(*params)


def test_compatible_runtime_uses_operator_host_and_strict_domain(monkeypatch):
    params = dict(
        sleep_enabled=False,
        revision=REV,
        lane_port=11436,
        lane_port_start=11436,
        lane_port_end=11499,
        peer_port_start=22000,
        cuda_visible_devices="1",
    )
    monkeypatch.setenv("LOGOS_MODEL_EXPRESS_IMAGE_DIGEST", "sha256:" + "1" * 64)
    monkeypatch.setenv("MX_WORKER_HOST", "node.example")
    monkeypatch.setattr(mx, "resolve_vllm_python", lambda binary: "/vllm/env/bin/python")
    check = Mock(return_value="f" * 64)
    monkeypatch.setattr(mx, "_check_runtime", check)
    ports = Mock(return_value=(22000, 22001))
    monkeypatch.setattr(mx, "_peer_ports", ports)
    args = ("vllm", "metadata.example:8001")
    env = mx.eligible_environment(*args, **params)
    assert env["MX_WORKER_HOST"] == "node.example"
    assert (env["MX_METADATA_PORT"], env["MX_WORKER_GRPC_PORT"]) == ("22000", "22001")
    assert env["MX_MODEL_REVISION"] == REV
    domain = json.loads(env["MX_P2P_TOPOLOGY"])[env["MX_P2P_TOPOLOGY_DOMAIN"]]
    assert len(domain) == 64
    assert env["MX_P2P_TOPOLOGY_ENFORCEMENT"] == "required"
    check.assert_called_once_with("/vllm/env/bin/python", False, "1")
    check.return_value = "b" * 64
    assert mx.eligible_environment(*args, **params)["MX_P2P_TOPOLOGY"] != env["MX_P2P_TOPOLOGY"]
    check.return_value = "f" * 64
    monkeypatch.setenv("LOGOS_MODEL_EXPRESS_IMAGE_DIGEST", "sha256:" + "2" * 64)
    assert mx.eligible_environment(*args, **params)["MX_P2P_TOPOLOGY"] != env["MX_P2P_TOPOLOGY"]
    ports.side_effect = OSError("address in use")
    assert mx.eligible_environment(*args, **params) is None
    ports.side_effect = None
    check.side_effect = subprocess.CalledProcessError(1, ["python"])
    assert mx.eligible_environment(*args, **params) is None
    check.side_effect = None
    monkeypatch.delenv("LOGOS_MODEL_EXPRESS_IMAGE_DIGEST")
    assert mx.eligible_environment(*args, **params) is None


@pytest.mark.parametrize("host", ["", "127.0.0.1", "0.0.0.0", "localhost", "127.0.0.7", "::1", "node:8000", "-local"])
def test_rejects_unusable_advertised_host(host):
    assert not mx._peer_host(host)


def test_capability_probe_checks_native_hook_and_ucx_vram(monkeypatch, capsys):
    class Base:
        def on_sleep(self):
            pass

    class Native(Base):
        pass

    nixl = Mock()
    agent = nixl.nixl_agent.return_value
    agent.get_backend_mem_types.return_value = ["VRAM_SEG"]
    cuda = SimpleNamespace(
        is_available=lambda: True, get_device_name=lambda n: "example", get_device_capability=lambda n: (9, 0)
    )
    torch = SimpleNamespace(__version__="2.12", version=SimpleNamespace(cuda="13.0", git_version="a"), cuda=cuda)
    modules = {
        "torch": torch,
        "modelexpress._nixl": SimpleNamespace(load_nixl_api=lambda: nixl),
        "modelexpress.engines.vllm.loader": SimpleNamespace(MxModelLoader=SimpleNamespace(load_model=lambda: None)),
        "vllm.model_executor.model_loader": SimpleNamespace(_LOAD_FORMAT_TO_MODEL_LOADER={"modelexpress": Native}),
        "vllm.model_executor.model_loader.modelexpress_loader": SimpleNamespace(ModelExpressModelLoader=Native),
    }
    for name, module in modules.items():
        monkeypatch.setitem(sys.modules, name, module)
    versions = {"nixl-cu13": "1.5.2", "modelexpress": "0.8.0", "vllm": "0.34.0"}
    monkeypatch.setattr(probe, "version", versions.__getitem__)
    monkeypatch.setattr(sys, "argv", ["probe", "--sleep"])
    assert probe.main() == 1
    for hook in ("on_sleep", "on_wake_up", "reload_model"):
        setattr(Native, hook, lambda self: None)
    assert probe.main() == 0
    assert "LOGOS_MODELEXPRESS_DOMAIN=" in capsys.readouterr().out
    agent.get_backend_mem_types.assert_called_once_with("UCX")
    agent.get_backend_mem_types.return_value = ["DRAM_SEG"]
    assert probe.main() == 1
    versions["modelexpress"] = "0.7.0"
    assert probe.main() == 1


def test_probe_uses_real_lane_cuda_order_and_requires_output(monkeypatch):
    process = Mock(return_value=SimpleNamespace(stdout="LOGOS_MODELEXPRESS_DOMAIN=" + "a" * 64))
    monkeypatch.setattr(subprocess, "run", process)
    monkeypatch.setenv("CUDA_DEVICE_ORDER", "FASTEST_FIRST")
    mx._check_runtime.cache_clear()
    assert mx._check_runtime("/engine/python", True, "2") == "a" * 64
    args, kwargs = process.call_args
    assert args[0][0] == "/engine/python" and args[0][-1] == "--sleep"
    assert kwargs["env"]["CUDA_DEVICE_ORDER"] == "PCI_BUS_ID"
    assert kwargs["env"]["CUDA_VISIBLE_DEVICES"] == "2"
    process.return_value.stdout = "probe failed"
    with pytest.raises(ValueError):
        mx._check_runtime("/engine/python", True, "3")
    mx._check_runtime.cache_clear()
