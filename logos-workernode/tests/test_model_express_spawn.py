"""ModelExpress selection and recovery at the regular worker spawn entry point."""

from types import SimpleNamespace
from unittest.mock import AsyncMock, Mock

import pytest

from logos_worker_node.model_express_evidence import PeerLoadEvidence
from logos_worker_node.models import LaneConfig, ProcessState, ProcessStatus, VllmConfig, VllmEngineConfig, WorkerConfig
from logos_worker_node.vllm_process import VllmProcessHandle

MODEL = "example/generative"
REVISION = "a" * 40


def serving_handle(tmp_path):
    cfg = VllmEngineConfig(model_express_server="metadata.test:8001", model_express_models={MODEL: REVISION})
    return VllmProcessHandle("test", 11436, WorkerConfig(cache_path=str(tmp_path)), cfg)


def lane(*args):
    return LaneConfig(model=MODEL, vllm=True, vllm_config=VllmConfig(extra_args=list(args)))


@pytest.mark.asyncio
async def test_only_matching_pinned_operator_model_can_probe_runtime(monkeypatch, tmp_path):
    handle = serving_handle(tmp_path)
    monkeypatch.setattr("logos_worker_node.metal.is_metal_backend", lambda: False)
    monkeypatch.setattr(handle, "_resolve_vllm_binary", lambda binary: [binary])
    check = Mock(return_value={"MX_MODEL_REVISION": REVISION})
    monkeypatch.setattr("logos_worker_node.model_express.eligible_environment", check)
    assert await handle._resolve_peer_loader(lane("--revision", "b" * 40)) is None
    assert await handle._resolve_peer_loader(lane("--revision", REVISION, "--load-format", "bitsandbytes")) is None
    overridden = lane("--revision", REVISION)
    overridden.vllm_config.env_overrides = {"CUDA_VISIBLE_DEVICES": "1"}
    assert await handle._resolve_peer_loader(overridden) is None
    assert await handle._resolve_peer_loader(lane("--revision", REVISION, "--hf-overrides", "{}")) is None
    assert await handle._resolve_peer_loader(lane("--revision", REVISION)) == {"MX_MODEL_REVISION": REVISION}
    check.assert_called_once()
    assert check.call_args.kwargs["lane_port"] == 11436
    assert check.call_args.kwargs["peer_port_start"] == 22000
    monkeypatch.setattr("logos_worker_node.metal.is_metal_backend", lambda: True)
    assert await handle._resolve_peer_loader(lane("--revision", REVISION)) is None
    check.assert_called_once()


@pytest.mark.asyncio
@pytest.mark.parametrize("release_succeeds", [True, False])
async def test_failed_peer_attempt_is_quiesced_before_regular_lane_start(monkeypatch, tmp_path, release_succeeds):
    handle = serving_handle(tmp_path)
    required = lane("--revision", REVISION)
    monkeypatch.setattr(handle, "_resolve_peer_loader", AsyncMock(return_value={"MX_MODEL_REVISION": REVISION}))
    attempts = []

    async def start(config):
        assert config is required
        attempts.append(handle._peer_loader_env)
        if len(attempts) == 1:
            handle._peer_start_pid = 4321
            raise RuntimeError("loader unavailable")
        return ProcessStatus(state=ProcessState.RUNNING, pid=5432)

    quiesce = AsyncMock(side_effect=None if release_succeeds else RuntimeError("GPU release unconfirmed"))
    monkeypatch.setattr(handle, "_spawn_once", start)
    monkeypatch.setattr(handle, "_release_failed_peer_engine", quiesce)
    if release_succeeds:
        assert (await handle.spawn(required)).pid == 5432
        assert attempts == [{"MX_MODEL_REVISION": REVISION}, None]
        assert handle.startup_loader == "vllm"
    else:
        with pytest.raises(RuntimeError, match="unconfirmed"):
            await handle.spawn(required)
        assert len(attempts) == 1
        assert handle.startup_loader is None
    quiesce.assert_awaited_once_with(4321)
    assert handle.model_express_peer_verified is None


@pytest.mark.asyncio
async def test_peer_load_requires_a_completed_one_token_response(tmp_path):
    handle = serving_handle(tmp_path)
    handle._peer_evidence = PeerLoadEvidence()
    response = Mock()
    handle._http = SimpleNamespace(post=AsyncMock(return_value=response))
    response.json.return_value = {"choices": [], "usage": {"completion_tokens": 0}}
    assert not await handle._check_peer_loaded_model(MODEL)
    response.json.return_value = {"model": MODEL, "choices": [{"text": "3"}], "usage": {"completion_tokens": 1}}
    assert await handle._check_peer_loaded_model(MODEL)
    handle._peer_evidence.observe("1 NVIDIA GPU(s) were detected, but UCX CUDA support was not found!")
    assert not await handle._check_peer_loaded_model(MODEL)
    handle._peer_evidence = PeerLoadEvidence()
    response.json.return_value["model"] = "example/other-model"
    assert not await handle._check_peer_loaded_model(MODEL)


@pytest.mark.asyncio
async def test_failed_loader_checks_gpu_memory_of_children_after_group_exit(tmp_path, monkeypatch):
    handle = serving_handle(tmp_path)
    handle._process = SimpleNamespace(returncode=1)
    monkeypatch.setattr(handle, "_discover_child_pids", AsyncMock(return_value={2222}))

    async def kill_group():
        handle._known_child_pids.clear()

    monkeypatch.setattr(handle, "_kill_process", kill_group)
    monkeypatch.setattr("os.killpg", Mock(side_effect=ProcessLookupError))
    verify = AsyncMock(return_value=True)
    monkeypatch.setattr(handle, "_verify_vram_released", verify)
    await handle._release_failed_peer_engine(1111)
    verify.assert_awaited_once_with(1111, require_telemetry=True, child_pids={2222})


@pytest.mark.asyncio
async def test_unparseable_gpu_telemetry_prevents_peer_retry(tmp_path, monkeypatch):
    handle = serving_handle(tmp_path)
    proc = SimpleNamespace(returncode=0, communicate=AsyncMock(return_value=(b"GPU query unavailable", b"")))
    monkeypatch.setattr("asyncio.create_subprocess_exec", AsyncMock(return_value=proc))
    assert not await handle._verify_vram_released(1111, require_telemetry=True)
