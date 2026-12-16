"""Checkpoint tensors that vLLM keeps in host memory instead of VRAM.

Counting such a table as GPU weights makes a model look too big. Rules ship
here; a calibration that measured less than the estimate learns new ones.
"""

from __future__ import annotations

import json
import logging
import os
import threading
import time
from collections import Counter
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Callable, Iterable

logger = logging.getLogger(__name__)

# Architecture -> (config.json field set when the model has the table,
# tensor-name fragment of the table).
HOST_TABLE_ARCHITECTURES: dict[str, tuple[str, str]] = {
    "Qwen4ExpForCausalLM": ("ple_layer_ids", ".ple_embedding."),
    "Qwen4ExpForConditionalGeneration": ("ple_layer_ids", ".ple_embedding."),
    "Qwen4MoeForConditionalGeneration": ("ple_layer_ids", ".ple_embedding."),
}

LEARNED_FILENAME = "learned_host_tables.json"

# The KV cache only adds to the measured non-KV footprint, so an estimate
# far above it counts bytes that never reach the GPU.
DRIFT_RATIO = 1.25
DRIFT_MIN_MB = 4096.0
# A candidate explains the excess when within this share of it.
EXPLAIN_TOLERANCE = 0.15

# Tensors that always live in VRAM.
_GPU_RESIDENT_SEGMENTS = frozenset({"lm_head", "embed_tokens", "wte", "wpe"})
_MIN_CANDIDATE_BYTES = 1 << 30
_MAX_CANDIDATES = 3
_WHOLE_CHECKPOINT_SHARE = 0.9
_MAX_TENSOR_SHARE = 0.25


def table_only_shards(weight_map: dict[str, str], fragment: str) -> list[str]:
    """Shards whose every tensor contains ``fragment``; mixed shards count
    as GPU weights, so the estimate errs towards more VRAM."""
    only: dict[str, bool] = {}
    for tensor_name, shard in weight_map.items():
        only[shard] = only.get(shard, True) and fragment in f".{tensor_name}."
    return [shard for shard, is_table in only.items() if is_table]


def shards_bytes(shards: Iterable[str], sizes_by_name: dict[str, int]) -> int | None:
    """Total size of ``shards``; None if none or one has no size."""
    names = list(shards)
    if not names or any(name not in sizes_by_name for name in names):
        return None
    return sum(sizes_by_name[name] for name in names)


def host_table_candidates(
    index_json: dict[str, Any] | None, sizes_by_name: dict[str, int], total_bytes: int | None
) -> list[dict[str, Any]]:
    """Name fragments of tensors that fill whole shards, largest first, as
    ``{"fragment": ".name.", "bytes": n}``; bytes count only the shards
    ``table_only_shards`` returns. Common names such as ``layers`` are left
    out: a table is a small share of all tensors."""
    weight_map = (index_json or {}).get("weight_map") or {}
    tensors_per_shard: Counter[str] = Counter(weight_map.values())
    per_segment: dict[str, Counter[str]] = {}
    for tensor_name, shard in weight_map.items():
        for segment in set(tensor_name.split(".")):
            if segment and not any(ch.isdigit() for ch in segment) and segment not in _GPU_RESIDENT_SEGMENTS:
                per_segment.setdefault(segment, Counter())[shard] += 1

    by_shards: dict[frozenset[str], str] = {}
    for segment, per_shard in per_segment.items():
        if sum(per_shard.values()) > len(weight_map) * _MAX_TENSOR_SHARE:
            continue
        shards = frozenset(shard for shard, n in per_shard.items() if n == tensors_per_shard[shard])
        if shards and len(segment) > len(by_shards.get(shards, "")):
            by_shards[shards] = segment  # same shards: most specific name

    found: list[dict[str, Any]] = []
    for shards, segment in by_shards.items():
        size = shards_bytes(shards, sizes_by_name)
        if size is None or size < _MIN_CANDIDATE_BYTES:
            continue
        if total_bytes and size >= total_bytes * _WHOLE_CHECKPOINT_SHARE:
            continue
        found.append({"fragment": f".{segment}.", "bytes": size})
    found.sort(key=lambda c: c["bytes"], reverse=True)
    return found[:_MAX_CANDIDATES]


@dataclass(frozen=True)
class WeightDrift:
    """An HF weight estimate clearly above the calibration measurement."""

    excess_mb: float
    explained_by: dict[str, Any] | None  # candidate matching the excess
    message: str


def detect_weight_drift(
    model_name: str,
    architectures: list[str] | None,
    estimated_weights_mb: float,
    measured_non_kv_mb: float,
    candidates: list[dict[str, Any]] | None,
) -> WeightDrift | None:
    """Drift between the HF estimate and the non-KV measurement, else None."""
    if measured_non_kv_mb <= 0 or estimated_weights_mb <= 0:
        return None
    excess_mb = estimated_weights_mb - measured_non_kv_mb
    if excess_mb < DRIFT_MIN_MB or estimated_weights_mb < measured_non_kv_mb * DRIFT_RATIO:
        return None
    explained_by = next(
        (c for c in candidates or [] if abs(c["bytes"] / (1024 * 1024) - excess_mb) <= excess_mb * EXPLAIN_TOLERANCE),
        None,
    )
    head = (
        f"HF weight estimate for {model_name} ({', '.join(architectures or []) or 'unknown architecture'}) is "
        f"{estimated_weights_mb:.0f} MB but calibration measured {measured_non_kv_mb:.0f} MB outside the KV "
        f"cache, {excess_mb:.0f} MB less."
    )
    if explained_by is not None:
        tail = (
            f" The tensors matching {explained_by['fragment']} fill {explained_by['bytes'] / (1024 * 1024):.0f} MB "
            "of whole shards and explain it; they are probably kept in host memory."
        )
    elif candidates:
        listed = ", ".join(f"{c['fragment']} {c['bytes'] / (1024 * 1024):.0f} MB" for c in candidates)
        tail = f" No shard-filling tensor group matches that size (found: {listed})."
    else:
        tail = " No tensor group fills whole shards, so the cause is not a host-resident table of this layout."
    return WeightDrift(excess_mb=excess_mb, explained_by=explained_by, message=head + tail)


class LearnedHostTables:
    """Fragments learned from calibrations, in the state directory.

    A rule holds only for the vLLM version it was learned under (the offload
    default is vLLM's). Reads and writes never raise.
    """

    def __init__(self, state_dir: Path | None, vllm_version: Callable[[], str]) -> None:
        self._path = (state_dir / LEARNED_FILENAME) if state_dir is not None else None
        self._vllm_version = vllm_version
        self._lock = threading.Lock()
        self._rules: dict[str, dict[str, Any]] | None = None

    def _load(self) -> dict[str, dict[str, Any]]:
        if self._rules is not None:
            return self._rules
        rules: dict[str, dict[str, Any]] = {}
        if self._path is not None:
            try:
                with open(self._path, encoding="utf-8") as f:
                    raw = json.load(f)["rules"]
                for architecture, rule in raw.items():
                    rules[str(architecture)] = {
                        "fragment": str(rule["fragment"]),
                        "vllm_version": str(rule["vllm_version"]),
                        "learned_at": float(rule["learned_at"]),
                    }
            except FileNotFoundError:
                pass
            except (OSError, ValueError, KeyError, TypeError, AttributeError):
                logger.warning("[HF precheck] ignoring unreadable %s", self._path, exc_info=True)
                rules = {}
        self._rules = rules
        return rules

    def _current_version(self) -> str:
        try:
            return self._vllm_version() or ""
        except Exception:  # noqa: BLE001
            return ""

    def fragments_for(self, architectures: Iterable[str]) -> list[str]:
        """Fragments learned for these architectures, for this vLLM version."""
        version = self._current_version()
        if not version:
            return []
        with self._lock:
            rules = self._load()
            found = [rules[a]["fragment"] for a in architectures if a in rules and rules[a]["vllm_version"] == version]
        return list(dict.fromkeys(found))

    def learn(self, architectures: Iterable[str], fragment: str) -> bool:
        """Remember ``fragment`` for architectures without a shipped rule."""
        version = self._current_version()
        if not version:
            return False
        with self._lock:
            rules = self._load()
            changed = False
            for architecture in architectures:
                if architecture in HOST_TABLE_ARCHITECTURES:
                    continue
                known = rules.get(architecture)
                if known and known["fragment"] == fragment and known["vllm_version"] == version:
                    continue
                rules[architecture] = {"fragment": fragment, "vllm_version": version, "learned_at": time.time()}
                changed = True
            if changed:
                self._persist(rules)
            return changed

    def _persist(self, rules: dict[str, dict[str, Any]]) -> None:
        if self._path is None:
            return
        tmp = self._path.with_suffix(".tmp")
        try:
            self._path.parent.mkdir(parents=True, exist_ok=True)
            with open(tmp, "w", encoding="utf-8") as f:
                json.dump({"rules": rules}, f)
            os.replace(tmp, self._path)
        except OSError:
            logger.warning("[HF precheck] could not save %s", self._path, exc_info=True)
