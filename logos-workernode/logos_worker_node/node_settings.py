"""Node-wide settings that the worker reads from Logos.

A settings document holds only the keys an admin set; a key it lacks leaves the
value of config.yml in force. Of these, the global vLLM flags reach every
plan, the GPU pool the next lane placement and the performance score the next
status. The reboot on a stuck GPU, the GPU poll interval and the intervals of
the Logos connection take effect at the next start.
"""

from __future__ import annotations

import copy
import logging
import re
from pathlib import Path
from typing import Any

import yaml

from logos_worker_node.models import AppConfig

logger = logging.getLogger(__name__)

SYNC_NODE_SETTINGS_ACTION = "sync_node_settings"
# Node settings by key: (config section, kind, limits, needs a restart).
# Kinds: "int" (lowest, highest), "bool", "fraction", "multimodal", "nccl_level",
# "nccl_subsystems", "domains". The "metal" section exists on a Metal worker only.
_SPEC: dict[str, tuple[str, str, Any, bool]] = {
    "gpu_poll_interval": ("worker", "int", (1, 300), True),
    "gpu_performance_score": ("worker", "int", (1, 10000), False),
    "heartbeat_interval_seconds": ("logos", "int", (1, 15), True),
    "reconnect_backoff_seconds": ("logos", "int", (1, 300), True),
    "status_refresh_interval_seconds": ("logos", "int", (1, 300), True),
    "vllm_metrics_interval_seconds": ("logos", "int", (1, 300), True),
    "flashinfer_loglevel": ("vllm", "int", (0, 10), False),
    "sharded_checkpoint_min_tensor_parallel_size": ("vllm", "int", (2, 64), False),
    "sharded_checkpoint_max_file_size_bytes": ("vllm", "int", (1, 1 << 40), False),
    "auto_reboot_on_stuck_gpu": ("worker", "bool", None, True),
    "prefetch_missing_models": ("worker", "bool", None, False),
    "disable_sleep_mode": ("vllm", "bool", None, False),
    "nccl_p2p_available": ("vllm", "bool", None, False),
    "sharded_checkpoint_enabled": ("vllm", "bool", None, False),
    "sharded_checkpoint_convert_on_spawn": ("vllm", "bool", None, False),
    "nccl_debug": ("vllm", "nccl_level", None, False),
    "nccl_debug_subsys": ("vllm", "nccl_subsystems", None, False),
    "allowed_media_domains": ("vllm", "domains", None, True),
    "memory_fraction": ("metal", "fraction", None, False),
    "use_paged_attention": ("metal", "bool", None, False),
    "multimodal_mode": ("metal", "multimodal", None, False),
}
SETTING_KEYS = ("global_extra_args", "gpu_devices", *_SPEC)
# Settings that only the next worker start puts into effect: the GPU collector, the
# lane manager, the bridge loops and the media relay take them over once, when they are created.
RESTART_KEYS = frozenset(key for key, spec in _SPEC.items() if spec[3])

_GPU_POOL = re.compile(r"^(all|none|\d+(,\d+)*)$")
_MULTIMODAL_MODES = frozenset({"auto", "text-only-compat", "multimodal-native"})
_NCCL_LEVELS = frozenset({"", "VERSION", "WARN", "INFO", "TRACE"})
_NCCL_SUBSYSTEMS = frozenset({"INIT", "COLL", "P2P", "SHM", "NET", "GRAPH", "TUNING", "ENV", "ALLOC"})
_HOST_LABEL = re.compile(r"[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?")


def normalize_node_settings(body: Any) -> dict[str, Any]:
    """Logos' answer as {revision, yaml_imported, settings}; raises if unusable."""
    if not isinstance(body, dict) or not isinstance(body.get("settings"), dict):
        raise RuntimeError("Logos node-settings response has no settings mapping")
    return {
        "revision": int(body.get("revision") or 0),
        "yaml_imported": bool(body.get("yaml_imported")),
        "settings": {key: value for key, value in body["settings"].items() if key in SETTING_KEYS},
    }


def settings_from_yaml(raw: dict[str, Any]) -> dict[str, Any]:
    """The node-wide settings a config.yml states, exactly as written."""
    engines = raw.get("engines") if isinstance(raw.get("engines"), dict) else {}
    vllm = engines.get("vllm") if isinstance(engines.get("vllm"), dict) else {}
    worker = raw.get("worker") if isinstance(raw.get("worker"), dict) else {}
    settings: dict[str, Any] = {}
    if isinstance(vllm.get("global_extra_args"), list):
        settings["global_extra_args"] = [str(arg) for arg in vllm["global_extra_args"]]
    logos = raw.get("logos") if isinstance(raw.get("logos"), dict) else {}
    if "gpu_devices" in worker:
        settings["gpu_devices"] = worker["gpu_devices"]
    metal = engines.get("metal") if isinstance(engines.get("metal"), dict) else {}
    sources = {"worker": worker, "logos": logos, "vllm": vllm, "metal": metal}
    for key, (section, _kind, _limits, _restart) in _SPEC.items():
        if key in sources[section]:
            settings[key] = sources[section][key]
    return settings


def settings_from_yaml_file(config_path: Path) -> dict[str, Any]:
    with config_path.open() as f:
        return settings_from_yaml(yaml.safe_load(f) or {})


def normalized(key: str, value: Any) -> Any:
    """The form the worker stores for a usable value, as the worker's own config would hold it."""
    if key == "global_extra_args":
        return [str(arg) for arg in value]
    kind = _SPEC.get(key, ("", ""))[1]
    if kind == "nccl_level":
        return value.strip().upper()
    if kind == "nccl_subsystems":
        return value.replace(" ", "").upper()
    if kind == "domains":
        return list(dict.fromkeys(name.lower() for name in value))
    return value


def usable(key: str, value: Any) -> bool:
    """Whether the worker can run with this value; a refused one is skipped, not fatal."""
    if key == "global_extra_args":
        return isinstance(value, list) and all(isinstance(arg, str) and arg.strip() for arg in value)
    if key == "gpu_devices":
        return isinstance(value, str) and bool(_GPU_POOL.match(value.strip()))
    if key not in _SPEC:
        return False
    _section, kind, limits, _restart = _SPEC[key]
    if kind == "bool":
        return isinstance(value, bool)
    if kind == "int":
        return isinstance(value, int) and not isinstance(value, bool) and limits[0] <= value <= limits[1]
    if kind == "fraction":
        return isinstance(value, (int, float)) and not isinstance(value, bool) and 0 < value <= 1
    if kind == "multimodal":
        return isinstance(value, str) and value in _MULTIMODAL_MODES
    if not isinstance(value, (str, list)) or (kind == "domains") != isinstance(value, list):
        return False
    if kind == "nccl_level":
        return value.strip().upper() in _NCCL_LEVELS
    if kind == "nccl_subsystems":
        names = value.replace(" ", "").upper()
        return names == "" or all(name in _NCCL_SUBSYSTEMS for name in names.split(","))
    return len(value) <= 200 and all(
        isinstance(n, str) and len(n) <= 253 and all(_HOST_LABEL.fullmatch(p) for p in n.split(".")) for n in value
    )


def apply_node_settings(cfg: AppConfig, settings: dict[str, Any], revision: int) -> list[str]:
    """Make ``settings`` the worker's, keeping config.yml's value for any key they lack.

    A key that Logos held before and no longer holds goes back to the value the
    worker had before Logos set it, which is config.yml's. Returns the keys that
    changed a value. Values the worker cannot use are logged and left as they are.
    """
    baseline = cfg.logos.node_settings_baseline
    changed = []
    for key in SETTING_KEYS:
        section = "vllm" if key == "global_extra_args" else _SPEC.get(key, ("worker",))[0]
        target = {"worker": cfg.worker, "logos": cfg.logos, "vllm": cfg.engines.vllm, "metal": cfg.engines.metal}[
            section
        ]
        if key not in settings:
            if key in baseline:
                original = baseline.pop(key)
                if getattr(target, key) != original:
                    setattr(target, key, original)
                    changed.append(key)
            continue
        value = settings[key]
        if not usable(key, value):
            logger.warning("[NodeSettings] Ignoring %s=%r: not a usable value", key, value)
            continue
        new = normalized(key, value)
        if getattr(target, key) != new:
            baseline.setdefault(key, copy.deepcopy(getattr(target, key)))
            setattr(target, key, new)
            changed.append(key)
    cfg.logos.node_settings_revision = revision
    return changed
