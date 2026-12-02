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
    fabric = {"UCX_NET_DEVICES": "test_hca:1", "UCX_TLS": "rc,cuda_copy"}
    monkeypatch.setattr(mx, "fabric_environment", lambda device: fabric)
    monkeypatch.setenv("UCX_TLS", "tcp")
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
    check.assert_called_once_with("/vllm/env/bin/python", False, "1", fabric)
    assert env["UCX_TLS"] == fabric["UCX_TLS"] and env["UCX_NET_DEVICES"] == fabric["UCX_NET_DEVICES"]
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


@pytest.fixture
def native_runtime(monkeypatch):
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
    torch = SimpleNamespace(
        __version__="2.12",
        version=SimpleNamespace(cuda="13.0", git_version="a"),
        cuda=cuda,
        empty=Mock(),
        uint8="uint8",
    )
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
    monkeypatch.setattr(sys, "argv", ["probe"])
    return SimpleNamespace(modules=modules, agent=agent, torch=torch, versions=versions, native=Native)


def test_capability_probe_checks_native_hook_and_ucx_vram(native_runtime, monkeypatch, capsys):
    agent = native_runtime.agent
    torch = native_runtime.torch
    monkeypatch.setattr(sys, "argv", ["probe", "--sleep"])
    assert probe.main() == 1
    for hook in ("on_sleep", "on_wake_up", "reload_model"):
        setattr(native_runtime.native, hook, lambda self: None)
    assert probe.main() == 0
    assert "LOGOS_MODELEXPRESS_DOMAIN=" in capsys.readouterr().out
    agent.get_backend_mem_types.assert_called_once_with("UCX")
    torch.empty.assert_called_once_with(4096, dtype=torch.uint8, device="cuda:0")
    agent.register_memory.assert_called_once_with([torch.empty.return_value], backends=["UCX"])
    agent.deregister_memory.assert_called_once_with(agent.register_memory.return_value, backends=["UCX"])
    agent.get_agent_metadata.return_value = b""
    assert probe.main() == 1
    assert agent.deregister_memory.call_count == 2
    agent.register_memory.side_effect = RuntimeError("could not register GPU memory")
    with pytest.raises(RuntimeError, match="could not register"):
        probe.main()
    agent.register_memory.side_effect = None
    agent.get_backend_mem_types.return_value = ["DRAM_SEG"]
    assert probe.main() == 1
    native_runtime.versions["modelexpress"] = "0.7.0"
    assert probe.main() == 1


def test_only_configured_active_rdma_port_is_eligible(tmp_path):
    port = tmp_path / "test_hca" / "ports" / "2"
    port.mkdir(parents=True)
    (port / "state").write_text("4: ACTIVE\n")
    (port / "link_layer").write_text("Ethernet\n")
    fabric = mx.fabric_environment("test_hca:2", tmp_path)
    assert fabric["UCX_TLS"] == fabric["NIXL_UCX_TLS"] == "rc,cuda_copy"
    assert fabric["UCX_NET_DEVICES"] == "test_hca:2"
    assert fabric["MX_RDMA_NIC_PIN"] == "off"
    assert fabric["UCX_IB_GPU_DIRECT_RDMA"] == "y"
    for device in ["eth0", "all", "test_hca:0", "../test_hca:2", "test_hca:1,test_hca:2", "test_hca:1"]:
        with pytest.raises((OSError, ValueError)):
            mx.fabric_environment(device, tmp_path)
    (port / "state").write_text("2: INIT")
    with pytest.raises(ValueError, match="not active"):
        mx.fabric_environment("test_hca:2", tmp_path)
    (port / "state").write_text("4: ACTIVE")
    (port / "link_layer").write_text("Unknown")
    with pytest.raises(ValueError, match="InfiniBand or RoCE"):
        mx.fabric_environment("test_hca:2", tmp_path)


def test_probe_uses_lane_cuda_order_and_rechecks_transport_diagnostics(monkeypatch):
    ok = "LOGOS_MODELEXPRESS_DOMAIN=" + "a" * 64
    process = Mock(return_value=SimpleNamespace(stdout=ok, stderr=""))
    monkeypatch.setattr(subprocess, "run", process)
    monkeypatch.setenv("CUDA_DEVICE_ORDER", "FASTEST_FIRST")
    monkeypatch.setenv("UCX_TLS", "tcp")
    fabric = {"UCX_TLS": "rc,cuda_copy", "UCX_NET_DEVICES": "test_hca:2"}
    assert mx._check_runtime("/engine/python", True, "2", fabric) == "a" * 64
    args, kwargs = process.call_args
    assert args[0][0] == "/engine/python" and args[0][-1] == "--sleep"
    assert kwargs["env"]["CUDA_DEVICE_ORDER"] == "PCI_BUS_ID"
    assert kwargs["env"]["CUDA_VISIBLE_DEVICES"] == "2"
    assert kwargs["env"]["UCX_TLS"] == fabric["UCX_TLS"]
    for field in ("stdout", "stderr"):
        for warning in [
            "1 NVIDIA GPU(s) were detected, but UCX CUDA support was not found!",
            "1 IB device(s) were detected, but accelerated IB support was not found!",
            "UCX WARN network device 'test_hca:2' is not available",
            "UCX WARN transport 'rc' is not available",
            "UCX ERROR: Couldn't enable GPUDirect RDMA. Please make sure dmabuf is supported.",
        ]:
            process.return_value = SimpleNamespace(stdout=ok, stderr="")
            setattr(process.return_value, field, getattr(process.return_value, field) + "\n" + warning)
            with pytest.raises(ValueError, match="rejected"):
                mx._check_runtime("/engine/python", True, "2", fabric)
    process.return_value = SimpleNamespace(stdout="probe failed", stderr="")
    with pytest.raises(ValueError, match="fingerprint"):
        mx._check_runtime("/engine/python", True, "2", fabric)


@pytest.mark.parametrize("missing", ["cuda", "adapter", "registry", "nixl", "registration"])
def test_probe_refuses_runtime_without_native_gpu_loading(native_runtime, monkeypatch, missing):
    runtime = native_runtime
    if missing == "cuda":
        monkeypatch.setattr(runtime.torch.cuda, "is_available", lambda: False)
    elif missing == "adapter":
        adapter = runtime.modules["modelexpress.engines.vllm.loader"]
        monkeypatch.delattr(adapter.MxModelLoader, "load_model")
    elif missing == "registry":
        registry = runtime.modules["vllm.model_executor.model_loader"]._LOAD_FORMAT_TO_MODEL_LOADER
        monkeypatch.setitem(registry, "modelexpress", object())
    elif missing == "nixl":
        monkeypatch.setattr(runtime.modules["modelexpress._nixl"], "load_nixl_api", lambda: None)
    else:
        runtime.agent.register_memory.return_value = None
    assert probe.main() == 1
    runtime.agent.get_agent_metadata.assert_not_called()
    runtime.agent.deregister_memory.assert_not_called()


def test_unrestricted_gpu_probe_clears_an_inherited_cuda_mask(monkeypatch):
    process = Mock(return_value=SimpleNamespace(stdout="LOGOS_MODELEXPRESS_DOMAIN=" + "a" * 64, stderr=""))
    monkeypatch.setattr(subprocess, "run", process)
    monkeypatch.setenv("CUDA_VISIBLE_DEVICES", "1")
    mx._check_runtime("/engine/python", False, None, {})
    assert "CUDA_VISIBLE_DEVICES" not in process.call_args.kwargs["env"]
    assert "--sleep" not in process.call_args.args[0]


@pytest.mark.parametrize(("server", "revision"), [("", REV), ("metadata.test:8001", "main")])
def test_unconfigured_or_mutable_model_never_probes_optional_loader(monkeypatch, server, revision):
    check = Mock()
    monkeypatch.setattr(mx, "_check_runtime", check)
    if revision != REV:
        assert not mx.matches_pinned_revision(["--revision", revision], revision)
    assert (
        mx.eligible_environment(
            "vllm",
            server,
            sleep_enabled=False,
            revision=revision,
            lane_port=11436,
            lane_port_start=11436,
            lane_port_end=11499,
            peer_port_start=22000,
        )
        is None
    )
    check.assert_not_called()
