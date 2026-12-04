"""Calibration keys: the hardware, vLLM and config a calibration is valid for.

Logos compares a node's current key with the key a calibration was measured
under; any difference marks the calibration stale.

The key holds the conditions a measurement depends on. The operator's choice
inside what was measured (KV cache size, context length, tensor-parallel size)
is not one of them: it is covered by the calibration or it is not, and it is
tracked by the configuration fingerprint, which never triggers a measurement.
"""

from __future__ import annotations

import hashlib
import json
import logging
import re
from typing import Any, Iterable

from logos_worker_node.gpu_slice import parse_gpu_indices
from logos_worker_node.metal import is_metal_backend
from logos_worker_node.models import AppConfig, DeviceInfo, MetalConfig, model_can_sleep
from logos_worker_node.vllm_compat import DEFAULT_VLLM

logger = logging.getLogger(__name__)

_KEY_SCHEMA = 1
# The operator's pick inside what the calibration measured; calibration ignores all of them and measures every
# tensor-parallel size that works, the full KV cache range and the contexts it reaches.
SELECTION_KEYS = frozenset({"kv_cache_memory_bytes", "max_model_len", "tensor_parallel_size"})
# A KV size a calibration is pinned to; unlike the pick above, it shapes the
# measurement and therefore belongs to the key.
CALIBRATION_KV_KEY = "calibration_kv_cache_memory_bytes"
CALIBRATION_CONTEXT_KEY = "calibration_fixed_max_model_len"
# Launch-contract revision for CUDA probes with prefix caching disabled.
# These profiles are valid only when the negative CLI flag is explicit;
# unaffected default/true and Metal plans retain their existing keys.
_PREFIX_CACHING_CLI_EXPLICIT_NO = 2


def _canonical(value: Any) -> str:
    return json.dumps(value, sort_keys=True, separators=(",", ":"), default=str)


def key_hash(key: dict[str, Any]) -> str:
    return hashlib.sha256(_canonical(key).encode("utf-8")).hexdigest()


def _configured(plan: dict[str, Any]) -> dict[str, Any]:
    """What the operator configured; the GPU pin is node layout, ``_``-keys bookkeeping."""
    return {k: v for k, v in plan.items() if k not in ("model", "gpu_devices") and not str(k).startswith("_")}


def plan_hash(plan: dict[str, Any], *, metal: bool = False) -> str:
    """Hash of what a calibration of the model's lane depends on.

    It leaves out the choice inside what was measured, so changing the KV
    cache size, the context length or the tensor-parallel size does not
    invalidate a calibration. Metal
    measures one point, with the context length it is given, and finds no
    range: the context length stays in its hash.
    """
    left_out = SELECTION_KEYS - {"max_model_len"} if metal else SELECTION_KEYS
    relevant = {k: v for k, v in _configured(plan).items() if k not in left_out}
    return hashlib.sha256(_canonical(relevant).encode("utf-8")).hexdigest()


def config_fingerprint(plan: dict[str, Any]) -> str:
    """Hash of everything configured for the lane, the choice included.

    It tells configurations apart for preferring a shared calibration; it never
    makes a calibration stale.
    """
    return hashlib.sha256(_canonical(_configured(plan)).encode("utf-8")).hexdigest()


def calibration_plan(plan: dict[str, Any], *, keep_tensor_parallel: bool = False) -> dict[str, Any]:
    """The plan a calibration measures: the full range, whatever the lane is set to.

    Separate measurement pins select one KV size and, optionally, its exact context.
    The tensor-parallel search drops the chosen size once, before it starts; each
    attempt of that search then keeps the size it was given (``keep_tensor_parallel``).
    """
    left_out = SELECTION_KEYS - {"tensor_parallel_size"} if keep_tensor_parallel else SELECTION_KEYS
    measured = {k: v for k, v in plan.items() if k not in left_out and k != CALIBRATION_KV_KEY}
    pinned = plan.get(CALIBRATION_KV_KEY)
    if pinned:
        measured["kv_cache_memory_bytes"] = pinned
    if CALIBRATION_CONTEXT_KEY in plan:
        context = plan[CALIBRATION_CONTEXT_KEY]
        if not isinstance(pinned, str) or not re.fullmatch(r"[1-9][0-9]*[MG]", pinned):
            raise ValueError(f"{CALIBRATION_CONTEXT_KEY} requires {CALIBRATION_KV_KEY} in whole MiB (M) or GiB (G)")
        if type(context) is not int or context < 0:
            raise ValueError(f"{CALIBRATION_CONTEXT_KEY} must be a nonnegative integer (0 for auto)")
        measured["max_model_len"] = context
    return measured


def gpu_classes(devices: Iterable[DeviceInfo]) -> list[dict[str, Any]]:
    """Distinct GPU classes; the count is left out so TP can be compared."""
    classes = {
        (
            device.name,
            int(round(float(device.memory_total_mb or 0.0) / 256.0)) * 256,
            (device.extra or {}).get("compute_capability"),
        )
        for device in devices
    }
    return [
        {"name": name, "memory_mb": memory_mb, "compute_capability": capability}
        for name, memory_mb, capability in sorted(classes, key=_canonical)
    ]


def calibration_devices(plan: dict[str, Any], devices: list[DeviceInfo]) -> list[DeviceInfo]:
    """The GPUs whose classes a calibration of this plan depends on.

    An unpinned plan may be probed on whichever GPUs are idle and served on
    any of them later, so every GPU of the node counts.
    """
    indexed = {int((d.extra or {}).get("index", -1)): d for d in devices if (d.extra or {}).get("index") is not None}
    pinned = parse_gpu_indices(str(plan.get("gpu_devices") or ""))
    if not indexed or pinned is None:
        return list(devices)
    return [indexed[i] for i in pinned if i in indexed]


def compute_calibration_key(
    cfg: AppConfig,
    plan: dict[str, Any],
    devices: list[DeviceInfo],
    vllm_version: str,
) -> dict[str, Any]:
    model_name = str(plan.get("model") or "")
    metal = is_metal_backend()
    key = {
        "schema": _KEY_SCHEMA,
        "backend": "metal" if metal else "cuda",
        "gpus": gpu_classes(calibration_devices(plan, devices)),
        "vllm_version": vllm_version,
        "nccl_p2p_available": bool(cfg.engines.vllm.nccl_p2p_available) if cfg.engines else False,
        "sleep_enabled": (not metal) and model_can_sleep(cfg, model_name),
        "plan_hash": plan_hash(plan, metal=metal),
    }
    if metal and cfg.engines:
        key["metal"] = _metal_engine_settings(cfg.engines.metal)
    if not metal:
        from logos_worker_node.calibration import probe_attention_backend  # noqa: PLC0415

        # Only when the probe passes a backend, so keys of probes that leave the
        # choice to vLLM stay as they are.
        backend = probe_attention_backend(plan)
        if backend:
            key["attention_backend"] = backend
        # The shared store and local registry require exact key-hash equality.
        if not bool(plan.get("enable_prefix_caching", True)):
            key["enable_prefix_caching_cli"] = _PREFIX_CACHING_CLI_EXPLICIT_NO
    return key


def _metal_engine_settings(metal_config: MetalConfig) -> dict[str, Any]:
    """The node-wide Metal knobs calibration and serving both apply.

    The key is stored in clear, so free-form env overrides only as a hash.
    """
    return {
        "memory_fraction": metal_config.memory_fraction,
        "use_paged_attention": metal_config.use_paged_attention,
        "multimodal_mode": metal_config.multimodal_mode,
        "env_overrides_hash": hashlib.sha256(_canonical(metal_config.env_overrides).encode("utf-8")).hexdigest(),
    }


def serving_vllm_binary(cfg: AppConfig, default_binary: str) -> str:
    """The vllm CLI whose version a calibration on this node depends on.

    Metal serves from its own venv, never from the worker's environment.
    """
    if not is_metal_backend():
        return default_binary
    from logos_worker_node.metal import resolve_metal_vllm_binary  # noqa: PLC0415

    worker_binary = cfg.engines.metal.vllm_binary if cfg.engines else ""
    return resolve_metal_vllm_binary(default_binary, worker_binary) or default_binary


def calibration_keys(
    cfg: AppConfig,
    plans: list[dict[str, Any]],
    model_names: Iterable[str],
    devices: list[DeviceInfo],
    vllm_version: str,
) -> dict[str, dict[str, Any]]:
    """Calibration key per model; models without a plan use a bare one."""
    plan_by_model = {p["model"]: p for p in plans if p.get("model")}
    return {
        name: compute_calibration_key(cfg, plan_by_model.get(name) or {"model": name}, devices, vllm_version)
        for name in model_names
    }


def config_fingerprints(plans: list[dict[str, Any]], model_names: Iterable[str]) -> dict[str, str]:
    """Configuration fingerprint per model; models without a plan use a bare one."""
    plan_by_model = {p["model"]: p for p in plans if p.get("model")}
    return {name: config_fingerprint(plan_by_model.get(name) or {"model": name}) for name in model_names}


def node_config_fingerprints(cfg: AppConfig, plans: list[dict[str, Any]]) -> dict[str, str]:
    models = list(cfg.logos.configured_models) if cfg.logos else []
    return config_fingerprints(plans, models)


def node_selections(
    cfg: AppConfig, plans: list[dict[str, Any]]
) -> dict[str, tuple[float | None, int | None, int | None]]:
    """KV cache size (MB), context length and tensor-parallel size chosen for each configured model."""
    from logos_worker_node.calibration import _parse_kv_to_mb  # noqa: PLC0415

    plan_by_model = {p["model"]: p for p in plans if p.get("model")}
    result: dict[str, tuple[float | None, int | None, int | None]] = {}
    for name in cfg.logos.configured_models if cfg.logos else []:
        plan = plan_by_model.get(name) or {}
        kv_text = str(plan.get("kv_cache_memory_bytes") or "").strip()
        try:
            kv_mb = _parse_kv_to_mb(kv_text) if kv_text else None
        except ValueError:
            kv_mb = None
        context = plan.get("max_model_len")
        tp = plan.get("tensor_parallel_size")
        result[name] = (kv_mb, int(context) if context else None, int(tp) if tp else None)
    return result


def slice_gpu_counts(
    plans: list[dict[str, Any]], model_names: Iterable[str], devices: list[DeviceInfo]
) -> dict[str, int]:
    """GPUs each model may be calibrated and served on; the key leaves it out."""
    plan_by_model = {p["model"]: p for p in plans if p.get("model")}
    return {name: len(calibration_devices(plan_by_model.get(name) or {"model": name}, devices)) for name in model_names}


def node_slice_gpu_counts(cfg: AppConfig, plans: list[dict[str, Any]], devices: list[DeviceInfo]) -> dict[str, int]:
    models = list(cfg.logos.configured_models) if cfg.logos else []
    return slice_gpu_counts(plans, models, devices)


def node_calibration_keys(
    cfg: AppConfig, plans: list[dict[str, Any]], devices: list[DeviceInfo]
) -> dict[str, dict[str, Any]]:
    """Calibration key of every configured model, as the node runs it now."""
    models = list(cfg.logos.configured_models) if cfg.logos else []
    version = cached_vllm_version(serving_vllm_binary(cfg, DEFAULT_VLLM))
    return calibration_keys(cfg, plans, models, devices, version)


_vllm_versions: dict[str, str] = {}


def cached_vllm_version(vllm_binary: str) -> str:
    """vLLM version of the serving interpreter; resolving it may fork.

    An unknown version is not cached: a probe that timed out once would
    otherwise change every calibration key of this process.
    """
    if vllm_binary in _vllm_versions:
        return _vllm_versions[vllm_binary]
    from logos_worker_node.sharded_checkpoint import resolve_vllm_version  # noqa: PLC0415

    try:
        version = resolve_vllm_version(vllm_binary)
    except Exception:  # noqa: BLE001
        version = ""
    if version:
        _vllm_versions[vllm_binary] = version
    else:
        logger.warning("vLLM version of %s is unknown; calibration keys omit it", vllm_binary)
    return version
