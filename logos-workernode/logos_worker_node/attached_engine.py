"""One static vLLM engine in the same pod as the Logos bridge."""

from __future__ import annotations

import asyncio
from datetime import datetime, timezone

import httpx

from logos_worker_node.config import _parse_kv_to_mb
from logos_worker_node.lane_manager import LaneManager
from logos_worker_node.model_profiles import ModelProfileRegistry
from logos_worker_node.models import (
    AppConfig,
    DeviceSummary,
    LaneApplyResult,
    LaneConfig,
    LaneStatus,
    LoadedModel,
    ProcessState,
    ProcessStatus,
)
from logos_worker_node.node_config import plans_from_app_config
from logos_worker_node.profile_fingerprint import config_fingerprint
from logos_worker_node.vllm_process import VllmProcessHandle

ATTACHED_VLLM_VERSION = "0.34.0"


class AttachedDevices:
    async def get_snapshot(self) -> DeviceSummary:
        return DeviceSummary(
            timestamp=datetime.now(timezone.utc), mode="none", degraded_reason="GPU assigned to the engine container"
        )


class AttachedEngine(VllmProcessHandle):
    """Use vLLM's HTTP operations. Kubernetes owns the process and its GPU."""

    def __init__(self, cfg: AppConfig):
        lane = cfg.static_lanes[0]
        super().__init__(lane.lane_id, cfg.attached_engine_port, cfg.worker, cfg.engines.vllm)
        self._lane_config = lane
        self._rust_server = cfg.attached_rust_text
        self.available = False
        self.context_length = 0

    async def init(self) -> None:
        self._http = httpx.AsyncClient(base_url=self._base_url(), trust_env=False, timeout=10.0)

    def status(self) -> ProcessStatus:
        return ProcessStatus(state=ProcessState.RUNNING if self.available else ProcessState.ERROR)

    async def spawn(self, lane_config):
        raise ValueError("Kubernetes owns the engine process")

    async def stop(self):
        raise ValueError("Kubernetes owns the engine process")

    async def sleep(self, level: int = 1, mode: str = "wait"):
        if level != 1:
            raise ValueError("The static engine supports level 1 sleep; level 2 discards its model parameters")
        return await super().sleep(level=level, mode=mode)

    async def attach(self) -> None:
        # The operator releases the worker only after the restore condition is true.
        # Cold starts can also take minutes before the API listens on this port.
        async with asyncio.timeout(900):
            while True:
                try:
                    health = await self._http.get("/health")
                    if health.is_success:
                        break
                except httpx.RequestError:
                    pass
                await asyncio.sleep(2)
        response = await self._http.get("/version")
        response.raise_for_status()
        versions = response.json()
        if not isinstance(versions, dict):
            raise ValueError("Attached engine returned invalid version metadata")
        if self._rust_server:
            if any(versions.get(key) != ATTACHED_VLLM_VERSION for key in ("version", "rust_frontend_version")):
                raise ValueError(f"Expected attached vLLM and Rust API server {ATTACHED_VLLM_VERSION}")
        elif versions.get("version") != ATTACHED_VLLM_VERSION or "rust_frontend_version" in versions:
            raise ValueError(f"Expected attached vLLM {ATTACHED_VLLM_VERSION} with the Python API server")
        model = await self.show_model(self._lane_config.model)
        self.context_length = int((model or {}).get("max_model_len") or 0)
        if self.context_length <= 0:
            raise ValueError("Attached engine did not report the configured model and its context length")
        await self.verify_ready()
        self.available = True

    async def verify_ready(self) -> None:
        if await self.is_sleeping() is not False:
            raise ValueError("Attached engine did not confirm it is awake")
        await self.verify_generation()

    async def verify_generation(self) -> None:
        model = self._lane_config.model
        response = await self._http.post(
            "/v1/completions",
            json={"model": model, "prompt": "Hello", "max_tokens": 1, "temperature": 0},
            timeout=60.0,
        )
        response.raise_for_status()
        result = response.json()
        if (
            result.get("model") != model
            or not result.get("choices")
            or (result.get("usage") or {}).get("completion_tokens") != 1
        ):
            raise ValueError("Attached engine failed its one-token completion check")


class AttachedLaneManager(LaneManager):
    def __init__(self, cfg: AppConfig, profiles: ModelProfileRegistry):
        super().__init__(
            cfg.worker,
            cfg.engines.vllm,
            max_lanes=1,
            model_profiles=profiles,
            nvidia_smi_available=lambda: False,
            gpu_device_count=lambda: 0,
            auto_reboot_on_stuck_gpu=False,
        )
        self.engine = AttachedEngine(cfg)
        self.calibration_id = cfg.attached_calibration_id
        self._required_calibration_runtime = None
        if cfg.attached_rust_text:
            lane = self.engine.lane_config
            plan = next((p for p in plans_from_app_config(cfg) if p["model"] == lane.model), None)
            if (
                not plan
                or plan.get("env_overrides") != lane.vllm_config.env_overrides
                or plan.get("extra_args") != lane.vllm_config.extra_args
            ):
                raise ValueError("Rust lane requires the matching central calibration plan")
            self._required_calibration_runtime = {
                "config_fingerprint": config_fingerprint(plan),
                "vllm_version": ATTACHED_VLLM_VERSION,
            }
        self.register_static_lanes({self.engine.lane_id})
        self._handles[self.engine.lane_id] = self.engine
        self.metrics = {}
        self._probe_lock = asyncio.Lock()
        self.model_config_matches = True
        self.node_settings_match = True
        self.checked_model_revision = cfg.logos.node_config_revision
        self.checked_settings_revision = cfg.logos.node_settings_revision

    def calibrated(self) -> bool:
        profile = self._model_profiles.get_profile(self.engine.lane_config.model)
        if self._required_calibration_runtime is not None and (
            not profile or profile.calibration_runtime != self._required_calibration_runtime
        ):
            return False
        options = self.engine.lane_config.vllm_config
        # A fixed KV budget is measured by the ordinary calibrator on one actual
        # start. Compare its resulting parameters even when the calibration ID matches.
        if profile and options.kv_cache_memory_bytes:
            if (
                profile.tensor_parallel_size != options.tensor_parallel_size
                or profile.calibrated_kv_mb != _parse_kv_to_mb(options.kv_cache_memory_bytes)
                or profile.enforce_eager_at_calibration != options.enforce_eager
                or profile.calibration_max_num_seqs not in (None, options.max_num_seqs)
            ):
                return False
            context = self.engine.context_length or options.max_model_len
            if context and profile.calibration_max_model_len != context:
                return False
        return bool(
            self.model_config_matches
            and self.node_settings_match
            and profile
            and profile.calibration_id == self.calibration_id
            and profile.residency_source == "calibrated"
            and (profile.base_residency_mb or 0) > 0
            and not profile.calibration_stale
            and not profile.calibration_unsupported
        )

    async def attach(self) -> None:
        if not self.calibrated():
            raise ValueError("Attached engine requires its matching active central calibration")
        await self.engine.init()
        await self.engine.attach()
        if not self.calibrated():
            raise ValueError("Attached engine context differs from its calibrated measurement")
        self._remember_sleep_state(self.engine.lane_id, "awake")

    async def get_all_statuses(self) -> list[LaneStatus]:
        return [await self.get_lane_status(self.engine.lane_id)]

    async def get_lane_status(self, lane_id: str) -> LaneStatus:
        if lane_id != self.engine.lane_id:
            raise KeyError(lane_id)
        # Background health and metrics calls must never hold the inference admission lock.
        async with self._probe_lock:
            if lane_id not in self._transitions:
                await self._refresh(lane_id)
        return await self._get_status_unlocked(lane_id, probe_sleep=False)

    async def _refresh(self, lane_id: str) -> None:
        generation = self._sleep_state_generation.get(lane_id, 0)
        sleeping = await self.engine.is_sleeping()
        available = sleeping is not None
        if available and not self.engine.available and not sleeping:
            try:
                await self.engine.verify_generation()
            except (httpx.HTTPError, ValueError):
                available = False
        if available:
            self.metrics = await self.engine.get_backend_metrics()
        if lane_id in self._transitions or self._sleep_state_generation.get(lane_id, 0) != generation:
            return
        self.engine.available = available
        if available:
            self._remember_sleep_state(lane_id, "sleeping" if sleeping else "awake")

    async def _get_status_unlocked(self, lane_id: str, *, probe_sleep: bool = True) -> LaneStatus:
        engine = self.engine
        if lane_id != engine.lane_id:
            raise KeyError(lane_id)
        lane = engine.lane_config
        serving = engine.available and self.calibrated()
        state = self._known_sleep_state.get(lane_id, "unknown")
        active = self._active_requests.get(lane_id, 0)
        runtime_state = "loaded"
        if not serving:
            runtime_state = "error"
        elif state == "sleeping":
            runtime_state = "sleeping"
        elif active:
            runtime_state = "running"
        return LaneStatus(
            lane_id=lane_id,
            lane_uid=f"vllm:{lane_id}",
            model=lane.model,
            port=engine.port,
            is_static=True,
            process=engine.status(),
            runtime_state=runtime_state,
            routing_url=engine._base_url(),
            num_parallel=lane.num_parallel,
            context_length=engine.context_length,
            sleep_mode_enabled=True,
            sleep_state=state if serving else "unknown",
            transition=self._transitions.get(lane_id),
            active_requests=active,
            loaded_models=[LoadedModel(name=lane.model)] if serving else [],
            lane_config=lane,
            backend_metrics=self.metrics,
            last_wake_from_sleep_s=engine.last_wake_from_sleep_s,
        )

    async def _wake_lane(self, lane_id: str) -> LaneStatus:
        # A failed wake cannot release or replace a pod-owned process.
        async with self._lock.scoped([lane_id]):
            if lane_id != self.engine.lane_id:
                raise KeyError(lane_id)
            self.engine.available = False
            await self.engine.wake_up()
            await self.engine.verify_ready()
            self.engine.available = True
            self._remember_sleep_state(lane_id, "awake")
            self._clear_transition(lane_id)
            self._record_event(lane_id, "wake", model=self.engine.lane_config.model, port=self.engine.port)
            return await self._get_status_unlocked(lane_id)

    async def add_lane(self, lane_config, **kwargs):
        raise ValueError("The engine pod has one immutable static lane")

    async def apply_lanes(self, desired: list[LaneConfig]) -> LaneApplyResult:
        if desired and desired != [self.engine.lane_config]:
            raise ValueError("Deploy a new engine pod to change its static lane")
        return LaneApplyResult(success=True, lanes=await self.get_all_statuses())

    async def reconfigure_lane(self, lane_id, updates, *, force_restart=False, **kwargs):
        if updates or force_restart:
            raise ValueError("Deploy a new engine pod to reconfigure or restart the lane")
        return await self.get_lane_status(lane_id)

    async def destroy_all(self):
        raise ValueError("Kubernetes owns the engine pod")

    async def destroy_lanes_on_gpus(self, gpu_set):
        raise ValueError("Kubernetes owns the engine pod")
