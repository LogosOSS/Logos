"""ModelExpress selection and recovery at the regular worker spawn entry point."""

import asyncio
import contextlib
import os
import signal
from types import SimpleNamespace
from unittest.mock import AsyncMock, Mock

import httpx
import pytest

from logos_worker_node.model_express_evidence import PeerLoadEvidence
from logos_worker_node.models import LaneConfig, ProcessState, ProcessStatus, VllmConfig, VllmEngineConfig, WorkerConfig
from logos_worker_node.vllm_process import VllmProcessHandle, _process_group_has_live_member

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
    sharded = lane("--revision", REVISION)
    sharded.vllm_config.tensor_parallel_size = 2
    assert await handle._resolve_peer_loader(sharded) is None
    assert await handle._resolve_peer_loader(lane("--revision", "b" * 40)) is None
    assert await handle._resolve_peer_loader(lane("--revision", REVISION, "--load-format", "bitsandbytes")) is None
    overridden = lane("--revision", REVISION)
    overridden.vllm_config.env_overrides = {"CUDA_VISIBLE_DEVICES": "1"}
    assert await handle._resolve_peer_loader(overridden) is None
    assert await handle._resolve_peer_loader(lane("--revision", REVISION, "--hf-overrides", "{}")) is None
    handle._vllm_engine_config.global_extra_args = [REVISION]
    assert await handle._resolve_peer_loader(lane("--revision")) is None
    handle._vllm_engine_config.global_extra_args = []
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
async def test_native_retry_retains_the_pinned_command_and_media_policy(monkeypatch, tmp_path):
    handle = serving_handle(tmp_path)
    handle._vllm_engine_config.allowed_media_domains = ["media.example"]
    monkeypatch.setattr("logos_worker_node.metal.is_metal_backend", lambda: False)
    monkeypatch.setattr("logos_worker_node.model_express.eligible_environment", lambda *a, **kw: {"UCX_TLS": "rc"})
    monkeypatch.setenv("UCX_TLS", "tcp")
    monkeypatch.setattr(handle, "_resolve_vllm_binary", lambda binary: ["vllm"])
    monkeypatch.setattr(handle, "_require_c_compiler", lambda: None)
    monkeypatch.setattr(handle, "_require_nvcc", lambda config: None)
    monkeypatch.setattr(handle, "_detect_cuda_arch", lambda: "9.0")
    monkeypatch.setattr(handle, "_discover_child_pids", AsyncMock(return_value=set()))
    monkeypatch.setattr(handle, "_release_failed_peer_engine", AsyncMock())
    monkeypatch.setattr(handle, "_wait_for_ready", AsyncMock(side_effect=[False, True]))
    monkeypatch.setattr(handle, "_stream_logs", AsyncMock())
    processes = [SimpleNamespace(pid=1111, returncode=1), SimpleNamespace(pid=2222, returncode=None)]
    create = AsyncMock(side_effect=processes)
    monkeypatch.setattr("asyncio.create_subprocess_exec", create)

    assert (await handle.spawn(lane("--revision", REVISION))).pid == 2222
    handle._release_failed_peer_engine.assert_awaited_once_with(1111)
    peer, native = create.await_args_list
    assert peer.args == (*native.args, "--load-format", "modelexpress")
    assert native.args[-4:] == ("--revision", REVISION, "--allowed-media-domains", "media.example")
    assert peer.kwargs["env"]["UCX_TLS"] == "rc"
    assert native.kwargs["env"]["UCX_TLS"] == "tcp"
    assert native.kwargs["env"]["VLLM_MEDIA_URL_ALLOW_REDIRECTS"] == "0"
    assert handle.startup_loader == "vllm"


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
@pytest.mark.parametrize("failure", ["missing_binary", "failed_query", "invalid_response"])
async def test_unavailable_gpu_telemetry_prevents_peer_retry(tmp_path, monkeypatch, failure):
    handle = serving_handle(tmp_path)
    proc = SimpleNamespace(
        returncode=int(failure == "failed_query"), communicate=AsyncMock(return_value=(b"GPU query unavailable", b""))
    )
    spawn = AsyncMock(return_value=proc)
    if failure == "missing_binary":
        spawn.side_effect = FileNotFoundError("nvidia-smi")
    monkeypatch.setattr("asyncio.create_subprocess_exec", spawn)
    assert not await handle._verify_vram_released(1111, require_telemetry=True)


@pytest.mark.asyncio
@pytest.mark.parametrize(("outcome", "verified"), [("transfer", True), ("disk", False), ("draft", False)])
async def test_worker_starts_peer_loader_and_publishes_streamed_transfer_result(
    monkeypatch, tmp_path, outcome, verified
):
    handle = serving_handle(tmp_path)
    config = lane("--revision", REVISION)
    fabric = {"MX_NIXL_BACKEND": "UCX", "UCX_TLS": "rc,cuda_copy"}
    monkeypatch.setattr(handle, "_resolve_peer_loader", AsyncMock(return_value=fabric))
    monkeypatch.setattr(handle, "_build_cmd", lambda lane_config: ["vllm", "serve", MODEL, "--revision", REVISION])
    monkeypatch.setattr(handle, "_require_c_compiler", lambda: None)
    monkeypatch.setattr(handle, "_require_nvcc", lambda lane_config: None)
    monkeypatch.setattr(handle, "_build_env", lambda lane_config: {"UCX_TLS": "tcp"})
    monkeypatch.setattr(handle, "_discover_child_pids", AsyncMock(return_value={2222}))

    role = "draft" if outcome == "draft" else "main"
    stdout = asyncio.StreamReader()
    lines = [
        "Serving engine startup",
        f"[Worker 0] MxModelLoader starting (model={MODEL}, p2p_enabled=True, p2p_role={role})",
        "[Worker 0] [TIMING] RDMA transfer complete: 3 tensors",
    ]
    if outcome == "disk":
        lines.append("[Worker 0] Strategy rdma failed, trying next: example")
    lines.append("[Worker 0] MxModelLoader.load_model() COMPLETE")
    stdout.feed_data(("\n".join(lines) + "\n").encode())
    stdout.feed_eof()
    process = SimpleNamespace(pid=1111, returncode=None, stdout=stdout)
    create = AsyncMock(return_value=process)
    monkeypatch.setattr("asyncio.create_subprocess_exec", create)

    # Readiness is observed after stdout has reached the worker, as on a serving engine.
    async def ready(timeout):
        await handle._log_task
        return True

    monkeypatch.setattr(handle, "_wait_for_ready", ready)
    reply = httpx.Response(
        200,
        request=httpx.Request("POST", "http://localhost/v1/completions"),
        json={"model": MODEL, "choices": [{"text": "3"}], "usage": {"completion_tokens": 1}},
    )
    handle._http = SimpleNamespace(post=AsyncMock(return_value=reply))
    status = await handle.spawn(config)
    assert status.pid == process.pid and status.state == ProcessState.RUNNING
    assert create.call_args.args[-4:] == ("--revision", REVISION, "--load-format", "modelexpress")
    assert create.call_args.kwargs["env"]["UCX_TLS"] == fabric["UCX_TLS"]
    assert handle.startup_loader == "modelexpress"
    assert handle.model_express_peer_verified is verified
    assert handle._known_child_pids == {2222}
    assert handle._peer_start_pid == process.pid
    handle._http.post.assert_awaited_once()


@pytest.mark.asyncio
@pytest.mark.parametrize("failure", ["no_connection", "timeout", "invalid_json"])
async def test_peer_decode_transport_or_response_error_prevents_readiness(tmp_path, failure):
    handle = serving_handle(tmp_path)
    if failure == "timeout":
        handle._http = SimpleNamespace(post=AsyncMock(side_effect=httpx.ReadTimeout("decode timeout")))
    elif failure == "invalid_json":
        invalid_response = httpx.Response(200, request=httpx.Request("POST", "http://localhost"), content=b"invalid")
        handle._http = SimpleNamespace(post=AsyncMock(return_value=invalid_response))
    assert not await handle._check_peer_loaded_model(MODEL)


@pytest.mark.asyncio
async def test_failed_loader_terminates_child_that_outlives_its_launcher(tmp_path, monkeypatch):
    handle = serving_handle(tmp_path)
    launcher = await asyncio.create_subprocess_exec(
        "sh", "-c", "sleep 60 & echo $!", stdout=asyncio.subprocess.PIPE, start_new_session=True
    )
    child = int((await launcher.stdout.readline()).decode())
    await launcher.wait()
    handle._process = launcher
    handle._process_group_id = launcher.pid
    monkeypatch.setattr(handle, "_discover_child_pids", AsyncMock(return_value=set()))
    verify = AsyncMock(return_value=True)
    monkeypatch.setattr(handle, "_verify_vram_released", verify)
    try:
        await handle._release_failed_peer_engine(launcher.pid)
        with pytest.raises(ProcessLookupError):
            os.killpg(launcher.pid, 0)
        assert not handle.has_stuck_vram
        verify.assert_awaited_once_with(launcher.pid, require_telemetry=True, child_pids=set())
    finally:
        with contextlib.suppress(ProcessLookupError):
            os.kill(child, signal.SIGKILL)


@pytest.mark.asyncio
@pytest.mark.parametrize("group_error", [None, PermissionError(), ProcessLookupError()])
async def test_peer_cleanup_refuses_unconfirmed_process_group_or_gpu_release(monkeypatch, tmp_path, group_error):
    handle = serving_handle(tmp_path)
    handle._process = SimpleNamespace(returncode=1)
    monkeypatch.setattr(handle, "_discover_child_pids", AsyncMock(return_value={2222}))
    monkeypatch.setattr(handle, "_kill_process", AsyncMock())
    monkeypatch.setattr("logos_worker_node.vllm_process._STOP_TIMEOUT", 0.05)
    monkeypatch.setattr("logos_worker_node.vllm_process._GROUP_EXIT_POLL_S", 0.01)
    monkeypatch.setattr(
        "logos_worker_node.vllm_process._process_group_has_live_member",
        Mock(side_effect=group_error, return_value=True),
    )
    monkeypatch.setattr("os.killpg", Mock())
    verify = AsyncMock(return_value=False)
    monkeypatch.setattr(handle, "_verify_vram_released", verify)
    with pytest.raises(RuntimeError, match="released its process group and GPU"):
        await handle._release_failed_peer_engine(1111)
    assert handle.has_stuck_vram
    if isinstance(group_error, ProcessLookupError):
        verify.assert_awaited_once_with(1111, require_telemetry=True, child_pids={2222})
    else:
        verify.assert_not_awaited()


@pytest.mark.asyncio
@pytest.mark.parametrize("has_pid", [False, True])
async def test_missing_peer_pid_or_fatal_gpu_blocks_native_retry(monkeypatch, tmp_path, has_pid):
    handle = serving_handle(tmp_path)
    monkeypatch.setattr(handle, "_resolve_peer_loader", AsyncMock(return_value={"MX_MODEL_REVISION": REVISION}))

    async def fail_start(config):
        if has_pid:
            handle._peer_start_pid = 1111
            handle._recent_logs.append("CUDA error: out of memory")
        raise RuntimeError("engine failed")

    start = AsyncMock(side_effect=fail_start)
    release = AsyncMock()
    monkeypatch.setattr(handle, "_spawn_once", start)
    monkeypatch.setattr(handle, "_release_failed_peer_engine", release)
    with pytest.raises(RuntimeError, match="engine failed"):
        await handle.spawn(lane("--revision", REVISION))
    start.assert_awaited_once()
    if has_pid:
        release.assert_awaited_once_with(1111)
    else:
        release.assert_not_awaited()
    assert handle.startup_loader is None


def test_zombies_left_in_a_process_group_do_not_count_as_live_members(tmp_path, monkeypatch):
    monkeypatch.setattr("os.killpg", Mock())
    for pid, state, pgid in [(10, "S", 7), (11, "Z", 1111), (12, "R", 7)]:
        (tmp_path / str(pid)).mkdir()
        (tmp_path / str(pid) / "stat").write_text(f"{pid} (python3 (x)) {state} 1 {pgid} {pgid} 0")
    assert not _process_group_has_live_member(1111, tmp_path)
    (tmp_path / "13").mkdir()
    (tmp_path / "13" / "stat").write_text("13 (vllm) S 1 1111 1111 0")
    assert _process_group_has_live_member(1111, tmp_path)
