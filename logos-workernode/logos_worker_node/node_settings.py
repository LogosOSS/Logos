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
# Whole-number settings: key -> (config section, lowest, highest, needs a restart).
_WHOLE = {
    "gpu_poll_interval": ("worker", 1, 300, True),
    "gpu_performance_score": ("worker", 1, 10000, False),
    "heartbeat_interval_seconds": ("logos", 1, 15, True),
    "reconnect_backoff_seconds": ("logos", 1, 300, True),
    "status_refresh_interval_seconds": ("logos", 1, 300, True),
    "vllm_metrics_interval_seconds": ("logos", 1, 300, True),
}
SETTING_KEYS = ("global_extra_args", "gpu_devices", "auto_reboot_on_stuck_gpu", *_WHOLE)
# Settings that only the next worker start puts into effect: the GPU collector, the
# lane manager and the bridge loops take them over once, when they are created.
RESTART_KEYS = frozenset({"auto_reboot_on_stuck_gpu"} | {key for key, spec in _WHOLE.items() if spec[3]})

_GPU_POOL = re.compile(r"^(all|none|\d+(,\d+)*)$")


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
    for key in ("gpu_devices", "auto_reboot_on_stuck_gpu"):
        if key in worker:
            settings[key] = worker[key]
    for key, (section, _low, _high, _restart) in _WHOLE.items():
        source = worker if section == "worker" else logos
        if key in source:
            settings[key] = source[key]
    return settings


def settings_from_yaml_file(config_path: Path) -> dict[str, Any]:
    with config_path.open() as f:
        return settings_from_yaml(yaml.safe_load(f) or {})


def usable(key: str, value: Any) -> bool:
    """Whether the worker can run with this value; a refused one is skipped, not fatal."""
    if key == "global_extra_args":
        return isinstance(value, list) and all(isinstance(arg, str) and arg.strip() for arg in value)
    if key == "gpu_devices":
        return isinstance(value, str) and bool(_GPU_POOL.match(value.strip()))
    if key == "auto_reboot_on_stuck_gpu":
        return isinstance(value, bool)
    if key in _WHOLE:
        _section, low, high, _restart = _WHOLE[key]
        return isinstance(value, int) and not isinstance(value, bool) and low <= value <= high
    return False


def apply_node_settings(cfg: AppConfig, settings: dict[str, Any], revision: int) -> list[str]:
    """Make ``settings`` the worker's, keeping config.yml's value for any key they lack.

    A key that Logos held before and no longer holds goes back to the value the
    worker had before Logos set it, which is config.yml's. Returns the keys that
    changed a value. Values the worker cannot use are logged and left as they are.
    """
    baseline = cfg.logos.node_settings_baseline
    changed = []
    for key in SETTING_KEYS:
        if key == "global_extra_args":
            target = cfg.engines.vllm
        else:
            target = cfg.logos if _WHOLE.get(key, ("worker",))[0] == "logos" else cfg.worker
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
        new = [str(arg) for arg in value] if key == "global_extra_args" else value
        if getattr(target, key) != new:
            baseline.setdefault(key, copy.deepcopy(getattr(target, key)))
            setattr(target, key, new)
            changed.append(key)
    cfg.logos.node_settings_revision = revision
    return changed
