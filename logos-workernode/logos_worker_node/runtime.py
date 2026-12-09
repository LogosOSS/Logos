"""Runtime status helpers for LogosWorkerNode."""

from __future__ import annotations

import asyncio
import logging
import re
import shutil
import sys
from collections import defaultdict
from datetime import datetime, timezone
from pathlib import Path

from fastapi import FastAPI

from logos_worker_node.model_profiles import ModelProfileRegistry
from logos_worker_node.models import (
    CapacitySummary,
    DeviceInfo,
    DeviceSummary,
    DiskSummary,
    HostMemorySummary,
    WorkerRuntimeStatus,
    merged_vllm_engine_overrides,
)
from logos_worker_node.vllm_process import resolve_startup_gmu

logger = logging.getLogger(__name__)

# Tracks the EduTelligence suite version, which is what the release workflow
# tags this worker's image with. Bump it with the rest of the release metadata.
SERVICE_VERSION = "3.0"

# Module import happens once at process startup, so this is a good proxy
# for the worker's process start time.
_PROCESS_STARTED_AT = datetime.now(timezone.utc)

# Commit this worker was built from. The Dockerfiles write it next to the
# logos_worker_node/ package; a run from a source checkout has no such file.
_BUILD_COMMIT_FILE = Path(__file__).parent.parent / "BUILD_COMMIT"
_COMMIT_SHA = re.compile(r"[0-9a-f]{7,40}")


def _read_version_checksum(path: Path = _BUILD_COMMIT_FILE) -> str:
    """Commit this worker was built from, or "unknown" when none was recorded."""
    try:
        value = path.read_text(encoding="utf-8").strip()
    except (OSError, ValueError):
        return "unknown"
    return value if _COMMIT_SHA.fullmatch(value) else "unknown"


# Fixed for the process lifetime, so it is read once rather than on every status.
_VERSION_CHECKSUM = _read_version_checksum()


def _on_macos() -> bool:
    """True when running on macOS, where /proc does not exist."""
    return sys.platform == "darwin"


def _read_proc_meminfo_kb() -> dict[str, float] | None:
    """Read /proc/meminfo values in kB. Returns None when unreadable."""
    meminfo_path = Path("/proc/meminfo")
    if not meminfo_path.exists():
        return None

    values_kb: dict[str, float] = {}
    try:
        for raw_line in meminfo_path.read_text(encoding="utf-8").splitlines():
            if ":" not in raw_line:
                continue
            key, raw_value = raw_line.split(":", 1)
            parts = raw_value.strip().split()
            if not parts:
                continue
            try:
                values_kb[key] = float(parts[0])
            except ValueError:
                continue
    except OSError:
        return None
    return values_kb


def _read_proc_meminfo_mb() -> tuple[float, float, float] | None:
    """Read MemTotal/MemAvailable in MiB. Returns (total, used, free) or None."""
    if _on_macos():
        from logos_worker_node.metal import read_host_memory_mb  # noqa: PLC0415

        return read_host_memory_mb()

    values_kb = _read_proc_meminfo_kb()
    if values_kb is None:
        return None
    total_kb = values_kb.get("MemTotal")
    available_kb = values_kb.get("MemAvailable")
    if not total_kb or available_kb is None:
        return None
    total_mb = total_kb / 1024.0
    free_mb = max(available_kb / 1024.0, 0.0)
    used_mb = max(total_mb - free_mb, 0.0)
    return total_mb, used_mb, free_mb


def _build_host_memory_summary() -> HostMemorySummary:
    """Always-on host RAM telemetry. Falls back to zeros when /proc is absent."""
    now = datetime.now(timezone.utc)

    if _on_macos():
        # source="sysctl" rather than "proc-meminfo" is deliberate. The master's
        # capacity planner gates cold loads on host RAM *in addition to* VRAM
        # (see _get_host_ram_available_mb, which requires "proc-meminfo" and
        # otherwise fails open). On unified memory those are the same pool, so
        # letting that second gate run would charge the same bytes twice and
        # reject lanes that fit. Reporting the real source keeps the planner on
        # the device gate alone, which is the correct one here.
        from logos_worker_node.metal import read_host_memory_mb, read_swap_mb  # noqa: PLC0415

        memory = read_host_memory_mb()
        if memory is None:
            return HostMemorySummary(timestamp=now, source="unavailable")
        total_mb, used_mb, available_mb = memory
        swap_total_mb, swap_used_mb = read_swap_mb()
        return HostMemorySummary(
            timestamp=now,
            source="sysctl",
            total_mb=total_mb,
            available_mb=available_mb,
            used_mb=used_mb,
            swap_total_mb=swap_total_mb,
            swap_used_mb=swap_used_mb,
        )

    values_kb = _read_proc_meminfo_kb()
    if values_kb is None:
        return HostMemorySummary(timestamp=now, source="unavailable")

    total_kb = values_kb.get("MemTotal")
    available_kb = values_kb.get("MemAvailable")
    if not total_kb or available_kb is None:
        return HostMemorySummary(timestamp=now, source="unavailable")

    total_mb = total_kb / 1024.0
    available_mb = max(available_kb / 1024.0, 0.0)
    used_mb = max(total_mb - available_mb, 0.0)
    swap_total_mb = float(values_kb.get("SwapTotal", 0.0)) / 1024.0
    swap_free_mb = float(values_kb.get("SwapFree", 0.0)) / 1024.0
    swap_used_mb = max(swap_total_mb - swap_free_mb, 0.0)
    return HostMemorySummary(
        timestamp=now,
        source="proc-meminfo",
        total_mb=total_mb,
        available_mb=available_mb,
        used_mb=used_mb,
        swap_total_mb=swap_total_mb,
        swap_used_mb=swap_used_mb,
    )


def existing_volume_path(path: str) -> Path:
    """*path*, or its nearest existing parent: the cache may not exist yet."""
    volume = Path(path)
    while not volume.exists() and volume != volume.parent:
        volume = volume.parent
    return volume


def _build_disk_summary(hf_home: str | None) -> DiskSummary:
    """Space on the volume holding the Hugging Face cache, or zeros when unknown."""
    now = datetime.now(timezone.utc)
    if not hf_home:
        return DiskSummary(timestamp=now)
    try:
        # Inside the try: resolving the path stats it, which fails with EIO on a
        # broken cache mount just like the usage read does.
        usage = shutil.disk_usage(existing_volume_path(hf_home))
    except OSError:
        logger.debug("Could not read disk usage for %s", hf_home, exc_info=True)
        return DiskSummary(timestamp=now, path=hf_home)
    mb = 1024 * 1024
    return DiskSummary(
        timestamp=now,
        source="statvfs",
        path=hf_home,
        total_mb=usage.total / mb,
        used_mb=usage.used / mb,
        free_mb=usage.free / mb,
    )


def _build_derived_device_summary(lanes) -> DeviceSummary:
    usage_by_device: dict[str, float] = defaultdict(float)
    for lane in lanes:
        selector = lane.effective_gpu_devices or lane.gpu_devices or "derived"
        key = selector if selector not in {"", "all", "none"} else "derived"
        usage_by_device[key] += float(lane.effective_vram_mb or 0.0)

    meminfo = _read_proc_meminfo_mb()
    if meminfo is not None:
        total, used, free = meminfo
        devices = [
            DeviceInfo(
                device_id="system",
                kind="derived",
                name="system-memory",
                memory_used_mb=used,
                memory_total_mb=total,
                memory_free_mb=free,
                extra={
                    "source": "proc-meminfo",
                    "lane_effective_vram_mb": sum(float(v or 0.0) for v in usage_by_device.values()),
                },
            )
        ]
        degraded_reason = "derived from lane telemetry and system memory"
    else:
        devices = [
            DeviceInfo(
                device_id=device_id,
                kind="derived",
                name=f"derived:{device_id}",
                memory_used_mb=used,
                memory_total_mb=used,
                memory_free_mb=0.0,
            )
            for device_id, used in sorted(usage_by_device.items())
            if used > 0
        ]
        total = sum(device.memory_total_mb for device in devices)
        used = sum(device.memory_used_mb for device in devices)
        free = 0.0
        degraded_reason = "derived from lane telemetry"

    return DeviceSummary(
        timestamp=datetime.now(timezone.utc),
        mode="derived" if devices else "none",
        nvidia_smi_available=False,
        degraded_reason=degraded_reason,
        devices=devices,
        total_memory_mb=total,
        used_memory_mb=used,
        free_memory_mb=free,
    )


async def build_runtime_status(app: FastAPI) -> WorkerRuntimeStatus:
    """Assemble the runtime status the bridge reports to the orchestrator.

    Covers the lanes, devices, capacity, host memory, node health and calibrated model profiles, plus the process
    start time and the commit this build came from, which tell one run of a worker from another.
    """
    cfg = app.state.config
    lane_manager = app.state.lane_manager
    gpu_collector = app.state.gpu_collector
    bridge = app.state.logos_bridge

    # Taken before the lanes are collected: every lifecycle change this
    # revision covers is reflected in them, and a later one may not be.
    lifecycle_revision = getattr(lane_manager, "status_revision", None)
    if not isinstance(lifecycle_revision, int):
        lifecycle_revision = None
    lanes = await lane_manager.get_all_statuses()
    lane_transfers = await lane_manager.lane_transfer_statuses()
    devices = await gpu_collector.get_snapshot()
    # The derived summary is the last resort: it is built only when the
    # collector has no device data at all (mode "none"). Both collectors
    # leave mode "none" exclusively for that state, so this also covers the
    # cases the availability flags describe — and keeps the degraded Metal
    # snapshot (mode "metal", telemetry_available False), which must not be
    # discarded: on macOS the derived summary would report the full host
    # hw.memsize as the device budget, overstating the Metal working set by
    # ~22% (see the metal.py design notes). A degraded snapshot still carries
    # the conservative sysctl working-set estimate plus the real wired-page
    # usage, and its telemetry_available=False already tells the flag-gating
    # consumers (main.py reporting, logosnode_provider) to keep their
    # conservative values until a real mlx probe succeeds.
    # A snapshot whose GPUs have all failed is kept as well: replacing it would
    # drop the fault list and report host memory as GPU capacity.
    if devices.mode == "none" and not devices.gpu_faults and not getattr(cfg, "attached_engine_port", None):
        devices = _build_derived_device_summary(lanes)

    capacity = CapacitySummary(
        lane_count=len(lanes),
        active_requests=sum(lane.active_requests for lane in lanes),
        loaded_lane_count=sum(1 for lane in lanes if lane.runtime_state == "loaded"),
        sleeping_lane_count=sum(1 for lane in lanes if lane.runtime_state == "sleeping"),
        cold_lane_count=sum(1 for lane in lanes if lane.runtime_state == "cold"),
        total_effective_vram_mb=sum(float(lane.effective_vram_mb or 0.0) for lane in lanes),
        free_memory_mb=float(devices.free_memory_mb or 0.0),
    )

    host_memory = _build_host_memory_summary()
    # Off the event loop: statvfs on a network mount can stall.
    disk = await asyncio.to_thread(_build_disk_summary, getattr(app.state, "hf_home", None))

    # Sample node-level health (GPU ERR/N/A, HF cache EIO/EROFS, …).
    # Stateless — re-evaluated each heartbeat so recovery is automatic
    # once ops fixes the underlying issue. When unhealthy, the bridge
    # surfaces the reason into WorkerRuntimeStatus.node_health and the
    # master orchestrator skips this worker.
    node_health_dict: dict | None = None
    try:
        from logos_worker_node.node_health import SensorResult, evaluate_node_health  # noqa: PLC0415

        if getattr(cfg, "attached_engine_port", None):
            engine_healthy = len(lanes) == 1 and lanes[0].runtime_state in {"loaded", "running", "sleeping"}
            engine_status = SensorResult("ok") if engine_healthy else SensorResult("engine-unavailable")
            _nh = evaluate_node_health(engine_probe=lambda: engine_status)
        else:
            _nh = evaluate_node_health()
        node_health_dict = _nh.to_dict()
        if not _nh.healthy:
            # Log loudly so the worker journal shows it too — the master
            # logs once on transition, but the worker should always show
            # the current state on every heartbeat for context.
            from logos_worker_node import logos_bridge as _lb  # noqa: PLC0415

            logger.error(
                "%sNODE UNHEALTHY%s reason=%s detail=%s",
                _lb._RED + _lb._BOLD,  # noqa: SLF001
                _lb._RESET,  # noqa: SLF001
                _nh.reason_code,
                _nh.reason_detail,
            )
    except Exception:  # noqa: BLE001
        logger.debug("node_health evaluation failed", exc_info=True)

    # Include model profiles if available
    model_profiles = None
    profiles_registry = getattr(app.state, "model_profiles", None)
    if profiles_registry is not None:
        model_profiles = profiles_registry.get_all_profiles()

    configured = _configured_vllm_by_model(cfg)
    startup_gmu = _startup_gmu_by_model(cfg, profiles_registry, devices)

    attached = isinstance(getattr(cfg, "attached_engine_port", None), int)
    return WorkerRuntimeStatus(
        reserved_engine_lane_id=lanes[0].lane_id if attached and len(lanes) == 1 else None,
        supports_benchmark_restart=not attached,
        supports_nightly_gpu_budget=_supports_nightly_gpu_budget(cfg.worker.gpu_devices, devices),
        worker_name=cfg.worker.name,
        worker_id=bridge.worker_id,
        service_version=SERVICE_VERSION,
        timestamp=datetime.now(timezone.utc),
        process_started_at=_PROCESS_STARTED_AT,
        version_checksum=_VERSION_CHECKSUM,
        lifecycle_revision=lifecycle_revision,
        transport=bridge.transport_status(),
        devices=devices,
        gpu_devices=cfg.worker.gpu_devices,
        host_memory=host_memory,
        disk=disk,
        capacity=capacity,
        lanes=lanes,
        lane_transfers=lane_transfers,
        model_profiles=model_profiles if model_profiles else None,
        max_lanes=cfg.worker.max_lanes,
        gpu_performance_score=cfg.worker.gpu_performance_score,
        sleep_mode_disabled=cfg.engines.vllm.disable_sleep_mode,
        node_health=node_health_dict,
        restore_gpu_pool_by_model=_restore_gpu_pools(cfg, devices),
        configured_vllm_by_model=configured or None,
        startup_gmu_by_model=startup_gmu or None,
    )


def _supports_nightly_gpu_budget(gpu_selector: str, devices: DeviceSummary) -> bool:
    """Nightly admission requires NVIDIA memory telemetry on a selectable GPU."""
    if not devices.nvidia_smi_available:
        return False
    from .lane_manager import LaneManager

    usable = {
        int(device.extra["index"])
        for device in devices.devices
        if (
            device.kind == "nvidia"
            and device.health != "faulted"
            and device.memory_total_mb > 0
            and str(device.extra.get("index", "")).isdigit()
        )
    }
    return bool(LaneManager._parse_gpu_selector(gpu_selector, usable.difference(devices.faulted_gpu_indices)))


def _restore_gpu_pools(cfg, devices: DeviceSummary) -> dict[str, list[int]]:
    """Publish the configured selection without disclosing engine environment variables."""
    from .lane_manager import LaneManager

    healthy = {
        int(device.extra["index"])
        for device in devices.devices
        if device.kind == "nvidia" and device.health == "ok" and str(device.extra.get("index", "")).isdigit()
    }
    worker_pool = set(LaneManager._parse_gpu_selector(cfg.worker.gpu_devices, healthy))
    static_models = {lane.model for lane in (*cfg.lanes, *cfg.static_lanes) if lane.gpu_devices}
    pools = {}
    for model in cfg.logos.configured_models or cfg.logos.capabilities_models or []:
        selection = cfg.logos.capabilities_overrides.get(model, {}).get("gpu_devices")
        env = merged_vllm_engine_overrides(cfg, model).get("env_overrides") or {}
        if (
            model in static_models
            or "CUDA_VISIBLE_DEVICES" in env
            or env.get("CUDA_DEVICE_ORDER", "PCI_BUS_ID") != "PCI_BUS_ID"
        ):
            continue  # Preserve the original lane when the operator controls its physical placement.
        else:
            pools[model] = LaneManager._parse_gpu_selector(selection, worker_pool)
    return pools


def _configured_vllm_by_model(cfg) -> dict[str, dict]:
    """Explicit per-model vLLM engine knobs via ``merged_vllm_engine_overrides``."""
    models: list[str] = []
    if getattr(cfg, "logos", None) is not None:
        models = list(cfg.logos.configured_models or cfg.logos.capabilities_models or [])
    out: dict[str, dict] = {}
    for model_name in models:
        merged = merged_vllm_engine_overrides(cfg, model_name)
        published = {
            key: value
            for key, value in merged.items()
            if key in {"gpu_memory_utilization", "tensor_parallel_size", "kv_cache_memory_bytes"}
        }
        if published:
            out[model_name] = published
    return out


def _startup_gmu_by_model(cfg, profiles_registry, devices: DeviceSummary) -> dict[str, dict]:
    """Per-model calculated startup GMU for orchestrator admission.

    Uses the same ``resolve_startup_gmu`` helper as spawn. Each entry carries
    ``gpu_memory_utilization`` and ``source`` (configured|derived|default).
    """
    models: list[str] = []
    if getattr(cfg, "logos", None) is not None:
        models = list(cfg.logos.configured_models or cfg.logos.capabilities_models or [])
    if not models:
        return {}
    # Match GpuCollector.per_gpu_vram_mb, the callback used by the spawner.
    totals = [float(dev.memory_total_mb or 0.0) for dev in devices.devices or []]
    per_gpu_total = sum(totals) / len(totals) if totals else 0.0
    out: dict[str, dict] = {}
    for model_name in models:
        overrides = merged_vllm_engine_overrides(cfg, model_name)
        explicit = overrides.get("gpu_memory_utilization")
        try:
            explicit_f = float(explicit) if explicit is not None else None
        except (TypeError, ValueError):
            explicit_f = None
        profile = profiles_registry.get_profile(model_name) if profiles_registry is not None else None
        tp = 1
        if "tensor_parallel_size" in overrides:
            try:
                tp = max(int(overrides["tensor_parallel_size"]), 1)
            except (TypeError, ValueError):
                tp = 1
        elif profile is not None and getattr(profile, "tensor_parallel_size", None):
            try:
                tp = max(int(profile.tensor_parallel_size), 1)
            except (TypeError, ValueError):
                tp = 1
        kv_mb = 0.0
        kv_raw = overrides.get("kv_cache_memory_bytes") or ""
        if kv_raw:
            kv_mb = float(ModelProfileRegistry._parse_kv_cache_to_mb(str(kv_raw)) or 0.0)
        loaded = getattr(profile, "loaded_vram_mb", None) if profile is not None else None
        resolution = resolve_startup_gmu(
            explicit_gmu=explicit_f,
            loaded_vram_mb=loaded,
            tensor_parallel_size=tp,
            per_gpu_total_mb=per_gpu_total,
            profile=profile,
            kv_cache_per_gpu_mb=kv_mb,
        )
        out[model_name] = {
            "gpu_memory_utilization": resolution.value_for_admission,
            "source": resolution.source,
        }
    return out
