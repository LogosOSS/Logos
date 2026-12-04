from datetime import datetime, timezone
from unittest.mock import AsyncMock

import httpx
import pytest
from pydantic import ValidationError

from logos_worker_node import main
from logos_worker_node.attached_engine import AttachedDevices, AttachedEngine, AttachedLaneManager
from logos_worker_node.lane_manager import LaneNotServingError
from logos_worker_node.logos_bridge import LogosBridgeClient
from logos_worker_node.model_profiles import ModelProfileRegistry
from logos_worker_node.models import AppConfig
from logos_worker_node.runtime import build_runtime_status

MODEL = "example/generator"


def config(**overrides):
    data = {
        "attached_engine_port": 8000,
        "attached_calibration_id": 41,
        "worker": {"port": 8080, "max_lanes": 1},
        "logos": {"enabled": True, "capabilities_models": [MODEL]},
        "static_lanes": [{"lane_id": "engine", "model": MODEL, "vllm_config": {"enable_sleep_mode": True}}],
    }
    return AppConfig(**(data | overrides))


def calibration(**updates):
    return {
        MODEL: {
            "calibration_id": 41,
            "sync_revision": 1,
            "residency_source": "calibrated",
            "base_residency_mb": 1600,
            **updates,
        }
    }


class EngineAPI:
    def __init__(self):
        self.model = MODEL
        self.version = "0.34.0"
        self.version_metadata = {}
        self.awake = True
        self.live = True
        self.tokens = 1
        self.paths = []

    def request(self, request):
        path = request.url.path
        self.paths.append(path)
        assert request.url.host == "127.0.0.1"
        if path == "/is_sleeping" and not self.live:
            return httpx.Response(503)
        if path == "/sleep":
            self.awake = False
        elif path == "/wake_up":
            self.awake = True
        endpoints = {
            "/health": {},
            "/version": {"version": self.version, **self.version_metadata},
            "/v1/models": {"data": [{"id": self.model, "max_model_len": 4096}]},
            "/v1/completions": {
                "model": self.model,
                "choices": [{"text": "Hi"}],
                "usage": {"completion_tokens": self.tokens},
            },
            "/is_sleeping": {"is_sleeping": not self.awake},
            "/sleep": {},
            "/wake_up": {},
            "/reset_mm_cache": {},
        }
        if path == "/metrics":
            return httpx.Response(200, text="vllm:num_requests_running 1\n")
        return httpx.Response(200, json=endpoints[path])


@pytest.fixture
def engine_api(monkeypatch):
    api = EngineAPI()

    async def init(engine):
        engine._http = httpx.AsyncClient(base_url=engine._base_url(), transport=httpx.MockTransport(api.request))

    monkeypatch.setattr(AttachedEngine, "init", init)
    return api


def lane_manager():
    profiles = ModelProfileRegistry()
    profiles.replace_from_sync(calibration())
    return AttachedLaneManager(config(), profiles)


@pytest.mark.parametrize(
    "overrides",
    [
        {"attached_calibration_id": None},
        {"static_lanes": []},
        {"worker": {"port": 8000, "max_lanes": 1}},
        {"lanes": [{"model": "another"}]},
        {"logos": {"capabilities_models": ["other"]}},
    ],
)
def test_config_requires_dedicated_port_calibration_and_single_model(overrides):
    with pytest.raises(ValidationError):
        config(**overrides)


@pytest.mark.asyncio
async def test_attach_routes_drains_sleeps_and_wakes(engine_api):
    manager = lane_manager()
    try:
        await manager.attach()
        lane = await manager.acquire_lane_for_infer("engine")
        assert lane.is_static and lane.context_length == 4096 and lane.process.pid is None
        assert lane.routing_url == "http://127.0.0.1:8000"
        assert lane.vram_source == "unknown"
        await manager.decrement_active_requests("engine")
        with pytest.raises(ValueError, match="level 2"):
            await manager.sleep_lane("engine", level=2)
        assert "/sleep" not in engine_api.paths
        assert (await manager.sleep_lane("engine")).runtime_state == "sleeping"
        with pytest.raises(LaneNotServingError):
            await manager.acquire_lane_for_infer("engine")
        assert (await manager.wake_lane("engine")).runtime_state == "loaded"
        assert engine_api.paths.count("/v1/completions") == 2
        assert (await manager.apply_lanes([])).success
        with pytest.raises(ValueError):
            await manager.add_lane(lane.lane_config)
        with pytest.raises(ValueError):
            await manager.remove_lane("engine")
        with pytest.raises(ValueError):
            await manager.reconfigure_lane("engine", {}, force_restart=True)
    finally:
        await manager.close()


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("field", "value"), [("version", "0.35"), ("model", "wrong"), ("tokens", 0), ("awake", False), ("live", False)]
)
async def test_mismatched_engine_never_enters_service(engine_api, field, value):
    setattr(engine_api, field, value)
    manager = lane_manager()
    try:
        with pytest.raises(ValueError):
            await manager.attach()
        assert not manager.engine.available
    finally:
        await manager.close()


@pytest.mark.asyncio
async def test_python_profile_rejects_an_image_running_the_rust_server(engine_api):
    engine_api.version_metadata = {"rust_frontend_version": "0.34.0"}
    manager = lane_manager()
    try:
        with pytest.raises(ValueError, match="Python API server"):
            await manager.attach()
        assert not manager.engine.available
        assert engine_api.paths == ["/health", "/version"]
    finally:
        await manager.close()


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("versions", "accepted"),
    [
        ({}, False),
        ({"version": "0.34.1", "rust_frontend_version": "0.34.0"}, False),
        ({"rust_frontend_version": "0.34.1"}, False),
        ({"rust_frontend_version": "0.34.0"}, True),
    ],
)
async def test_rust_attach_checks_version_of_both_engine_and_http_server(engine_api, versions, accepted):
    cfg = config(
        static_lanes=[
            {
                "lane_id": "engine",
                "model": MODEL,
                "vllm_config": {
                    "enable_sleep_mode": True,
                    "extra_args": ["--language-model-only"],
                    "env_overrides": {"VLLM_USE_RUST_FRONTEND": "1"},
                },
            }
        ]
    )
    engine_api.version_metadata = versions
    engine = AttachedEngine(cfg)
    await engine.init()
    try:
        if accepted:
            await engine.attach()
        else:
            with pytest.raises(ValueError, match="Rust API server"):
                await engine.attach()
        assert engine.available is accepted
    finally:
        await engine.close()


@pytest.mark.asyncio
async def test_runtime_health_uses_actual_engine_and_central_profile(engine_api):
    cfg = config()
    cfg.logos.configured_models = [MODEL]
    cfg.logos.node_entries = [{"model_name": MODEL, "capability": {}, "overrides": {}}]
    app = main.create_app()
    bridge = LogosBridgeClient(app, cfg.logos)
    manager = lane_manager()
    app.state.config = cfg
    app.state.model_profiles = manager._model_profiles
    app.state.gpu_collector = AttachedDevices()
    app.state.lane_manager = manager
    app.state.logos_bridge = bridge
    await manager.attach()
    try:
        status = await build_runtime_status(app)
        assert status.devices.mode == "none" and not status.devices.telemetry_available
        assert not status.devices.devices and not status.supports_nightly_gpu_budget
        assert status.reserved_engine_lane_id == "engine" and not status.supports_benchmark_restart
        assert status.capacity.free_memory_mb == 0
        assert status.node_health["sensors"]["engine"]["state"] == "ok"
        assert "gpu" not in status.node_health["sensors"]
        async with httpx.AsyncClient(base_url="http://test", transport=httpx.ASGITransport(app=app)) as client:
            assert (await client.get("/health/attached")).status_code == 503
            bridge._connected = True
            bridge._last_connected_at = bridge._last_status_sent_at = datetime.now(timezone.utc)
            assert (await client.get("/health/attached")).json()["model"] == MODEL
            engine_api.live = False
            assert (await client.get("/health/attached")).status_code == 503
            with pytest.raises(LaneNotServingError):
                await manager.acquire_lane_for_infer("engine")
            engine_api.live = True
            assert (await client.get("/health/attached")).status_code == 200
            assert not (await bridge._execute_command("start_calibration_session", {}))["ok"]
            bridge._handle_sync_model_profiles({"profiles": calibration(calibration_stale=True, sync_revision=2)})
            assert cfg.logos.capabilities_models == []
            assert (await client.get("/health/attached")).status_code == 503
    finally:
        await manager.close()


@pytest.mark.asyncio
async def test_lifespan_never_starts_local_gpu_processes(engine_api, monkeypatch):
    cfg = config()
    app = main.create_app()
    monkeypatch.setattr(main, "load_config", lambda: cfg)
    monkeypatch.setattr(main, "_load_central_node_config", AsyncMock())
    monkeypatch.setattr(main, "_load_central_node_settings", AsyncMock())
    monkeypatch.setattr(LogosBridgeClient, "fetch_model_profiles", AsyncMock(return_value=calibration()))
    monkeypatch.setattr(LogosBridgeClient, "start", AsyncMock())
    monkeypatch.setattr(LogosBridgeClient, "stop", AsyncMock())
    monkeypatch.setattr(main, "GpuMetricsCollector", lambda **kwargs: pytest.fail("worker requested a GPU"))
    async with app.router.lifespan_context(app):
        assert isinstance(app.state.lane_manager, AttachedLaneManager)
        assert (await app.state.lane_manager.get_all_statuses())[0].runtime_state == "loaded"
    assert app.state.lane_manager.engine._http is None


@pytest.mark.asyncio
async def test_central_drift_revokes_inference_until_a_new_matching_revision(engine_api):
    cfg = config()
    entry = {"model_name": MODEL, "capability": {}, "overrides": {}}
    cfg.logos.node_entries = [entry]
    app = main.create_app()
    manager = lane_manager()
    app.state.config = cfg
    app.state.lane_manager = manager
    bridge = LogosBridgeClient(app, cfg.logos)
    await manager.attach()
    try:
        assert not (await bridge._handle_sync_node_config({"revision": 3, "entries": []}))["ok"]
        assert not (await bridge._handle_sync_node_config({"revision": 2, "entries": [entry]}))["ok"]
        with pytest.raises(LaneNotServingError):
            await manager.acquire_lane_for_infer("engine")
        assert (await bridge._handle_sync_node_config({"revision": 4, "entries": [entry]}))["ok"]
        assert cfg.logos.capabilities_models == [MODEL]
        assert not (await bridge._handle_sync_node_settings({"revision": 1, "settings": {"gpu_devices": "0"}}))["ok"]
        assert cfg.logos.capabilities_models == []
        assert (await bridge._handle_sync_node_settings({"revision": 2, "settings": {}}))["ok"]
        assert (await manager.acquire_lane_for_infer("engine")).runtime_state == "loaded"
        await manager.decrement_active_requests("engine")
    finally:
        await manager.close()


@pytest.mark.asyncio
async def test_failed_wake_decode_keeps_an_attached_lane_out_of_routing(engine_api):
    manager = lane_manager()
    try:
        await manager.attach()
        await manager.sleep_lane("engine")
        engine_api.tokens = 0
        with pytest.raises(ValueError, match="one-token"):
            await manager.wake_lane("engine")
        assert not manager.engine.available
        assert (await manager.get_lane_status("engine")).runtime_state == "error"
        with pytest.raises(LaneNotServingError):
            await manager.acquire_lane_for_infer("engine")
        engine_api.tokens = 1
        assert (await manager.get_lane_status("engine")).runtime_state == "loaded"
    finally:
        await manager.close()


@pytest.mark.asyncio
async def test_static_engine_controls_preserve_the_kubernetes_process(engine_api):
    manager = lane_manager()
    try:
        await manager.attach()
        lane = manager.engine.lane_config
        with pytest.raises(ValueError):
            await manager.engine.spawn(lane)
        with pytest.raises(ValueError):
            await manager.engine.stop()
        with pytest.raises(ValueError):
            await manager.destroy_all()
        with pytest.raises(ValueError):
            await manager.destroy_lanes_on_gpus({0})
        with pytest.raises(ValueError):
            await manager.apply_lanes([lane.model_copy(update={"model": "example/other-model"})])
        assert (await manager.reconfigure_lane("engine", {})).runtime_state == "loaded"
        await manager.acquire_lane_for_infer("engine")
        try:
            assert (await manager.get_lane_status("engine")).runtime_state == "running"
        finally:
            await manager.decrement_active_requests("engine")
        assert "/sleep" not in engine_api.paths
    finally:
        await manager.close()
