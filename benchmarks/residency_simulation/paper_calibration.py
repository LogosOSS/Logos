"""Fit the paper replay from the seed 42 NoSleep control, isolated from the policies under test."""

from __future__ import annotations

import csv
import hashlib
import json
import math
from bisect import bisect_right
from datetime import datetime
from pathlib import Path
from statistics import median

_PREFILL = Path(__file__).resolve().parents[2] / "e2e/harness/gpusim/timing_profiles/dual_ada_v1.json"
_PATTERNS = ("burst", "poisson", "sequential", "mixed")
# Nominal resident MiB across all ranks and KV capacity in tokens. The paper's
# frozen hardware setup uses measured loaded footprints and engine KV readback.
# The NoSleep snapshot's rolling loaded_vram_mb varies with past observations.
_HARDWARE = {
    "Qwen/Qwen3.6-35B-A3B": (79124, 412980),
    "google/gemma-3-12b-it": (40986, 205498),
    "google/gemma-3-4b-it": (23716, 551828),
    "meta-llama/Llama-3.1-8B-Instruct": (40222, 188416),
    "microsoft/Phi-4-reasoning": (40690, 57664),
}


def _sha256(path: Path) -> str:
    with path.open("rb") as source:
        return hashlib.file_digest(source, "sha256").hexdigest()


def _decode_buckets(streams: list[tuple[float, float, float]]) -> list[list[float]]:
    """Approximate active decodes at each stream midpoint within a single cell and model."""
    starts = sorted(start for start, _, _ in streams)
    ends = sorted(end for _, end, _ in streams)
    buckets = [[], [], [], []]
    for start, end, tpot_s in streams:
        mid = (start + end) / 2
        # Half-open intervals include this stream and exclude any that just ended.
        n = bisect_right(starts, mid) - bisect_right(ends, mid)
        buckets[bisect_right((2, 5, 17), n)].append(tpot_s)
    return buckets


def _read_cell(path: Path, contexts: dict[str, int], pairs: dict, buckets: dict, censored=None) -> int:
    streams = {model: [] for model in contexts}
    limited = 0
    seen = set()
    limit = csv.field_size_limit()
    try:
        # The export includes large text fields. Only retain numeric samples.
        csv.field_size_limit(max(limit, 1 << 24))
        with path.open(encoding="utf-8", newline="") as source:
            for row in csv.DictReader(source):
                if row["request_id"] in seen:
                    raise ValueError("Duplicate calibration request")
                seen.add(row["request_id"])
                # Bound the effect of long, unfinished decodes separately.
                # A timeout spent mostly waiting for the first token provides
                # no evidence of an unusually long output.
                if (
                    censored is not None
                    and row["error"]
                    and row["ttft_ms"]
                    and float(row["ttlt_ms"]) >= 3_600_000
                    and float(row["ttlt_ms"]) - float(row["ttft_ms"]) >= 1_800_000
                ):
                    censored[row["model"]] += 1
                if row["status_code"] != "200" or row["finish_reason"] not in ("stop", "length"):
                    continue
                model = row["model"]
                prompt = int(row["prompt_tokens"])
                remaining = contexts[model] - prompt
                if prompt <= 0 or remaining <= 0:
                    raise ValueError("Invalid prompt length")
                if row["finish_reason"] == "length":
                    # Preserve context exhaustion as a failed stream in the replay.
                    pairs[model].append([prompt, remaining])
                    limited += 1
                    continue
                if row["error"].strip():
                    continue
                output = int(row["completion_tokens"])
                if not 0 < output < remaining:
                    raise ValueError("Invalid successful completion length")
                pairs[model].append([prompt, output])
                sent = datetime.fromisoformat(row["sent_at"]).timestamp()
                first = sent + float(row["ttft_ms"]) / 1000
                end = datetime.fromisoformat(row["received_at"]).timestamp()
                tpot = float(row["tpot_ms"]) / 1000
                if not sent <= first < end or not 0 < tpot < math.inf:
                    raise ValueError("Invalid decode timing")
                streams[model].append((first, end, tpot))
    finally:
        csv.field_size_limit(limit)
    if len(seen) != 1500:
        raise ValueError("Expected 1,500 requests per calibration cell")
    for model, intervals in streams.items():
        for pooled, samples in zip(buckets[model], _decode_buckets(intervals), strict=True):
            pooled.extend(samples)
    return limited


def calibrate(root: Path) -> dict:
    """Read the replication package's results directory and return a portable replay profile."""
    control = root / "seed42/cells/anontool-nosleep"
    snapshot = control / "burst/model_profiles_calibration.json"
    profiles = list(json.loads(snapshot.read_text(encoding="utf-8")).values())
    prefill = json.loads(_PREFILL.read_text(encoding="utf-8"))["models"]
    hashes = {snapshot.name: _sha256(snapshot), _PREFILL.name: _sha256(_PREFILL)}
    if len(profiles) != 2 or any(profile.keys() != _HARDWARE.keys() for profile in profiles):
        raise ValueError("Expected two calibration profiles for the five paper models")
    for model in _HARDWARE:
        for key in ("calibration_max_model_len", "tensor_parallel_size"):
            if profiles[0][model][key] != profiles[1][model][key] or profiles[0][model][key] <= 0:
                raise ValueError(f"Inconsistent worker calibration for {key}")
    contexts = {model: int(profiles[0][model]["calibration_max_model_len"]) for model in _HARDWARE}
    pairs = {model: [] for model in _HARDWARE}
    buckets = {model: [[], [], [], []] for model in _HARDWARE}
    limited = 0
    censored = dict.fromkeys(contexts, 0)
    for pattern in _PATTERNS:
        path = control / pattern / "results_detailed.csv"
        hashes[f"{pattern}/{path.name}"] = _sha256(path)
        limited += _read_cell(path, contexts, pairs, buckets, censored)

    models = {}
    for model, (loaded, capacity) in _HARDWARE.items():
        if not all(buckets[model]):
            raise ValueError("Missing decode samples for a concurrency bucket")
        values = {
            key: median(float(profile[model][key]) for profile in profiles)
            for key in ("sleeping_residual_mb", "kv_budget_mb", "wake_from_sleep_time_s", "cold_load_time_s")
        }
        values["prefill_tokens_s"] = float(prefill[model]["prefill_tokens_s"])
        if any(not 0 < value < math.inf for value in values.values()):
            raise ValueError("Invalid calibration values")
        models[model] = {
            **values,
            "tensor_parallel_size": int(profiles[0][model]["tensor_parallel_size"]),
            "loaded_vram_mb": float(loaded),
            "kv_tokens": capacity,
            "pairs": sorted(pairs[model]),
            "decode_s": [median(bucket) for bucket in buckets[model]],
        }
    return {
        "models": models,
        "provenance": {
            "source": "NoSleep seed 42, pre-run burst calibration and four traffic profiles",
            "prefill": "Fastest-decile proxy including protocol overhead from dual_ada_v1.json",
            "decode": "Median TPOT in seconds for 1, 2–4, 5–16, 17+ concurrent completed streams of the model",
            "decode_samples": {model: list(map(len, samples)) for model, samples in buckets.items()},
            "length_limited": limited,
            "long_censored": censored,
            "sha256": hashes,
        },
    }


def control_lengths(root: Path, seed: int) -> tuple[dict, dict]:
    """Recover the joint workload in input order from an independent scheduler arm."""
    control = root / f"seed{seed}/cells/anontool-nosleep"
    cells = {}
    observed = {}
    hashes = {}
    stats = {"substituted": 0, "censored": 0}
    limit = csv.field_size_limit()
    try:
        csv.field_size_limit(max(limit, 1 << 24))
        for pattern in _PATTERNS:
            path = control / pattern / "results_detailed.csv"
            hashes[pattern] = _sha256(path)
            cell = {}
            with path.open(newline="") as source:
                for row in csv.DictReader(source):
                    index = int(row["request_id"].rsplit("-", 1)[1]) - 1
                    if index in cell:
                        raise ValueError("Duplicate input")
                    pair = None
                    if row["prompt_tokens"] and row["completion_tokens"] and row["finish_reason"] in {"length", "stop"}:
                        pair = [int(row["prompt_tokens"]), int(row["completion_tokens"])]
                        observed.setdefault(index, []).append(pair)
                    long = bool(row["ttft_ms"]) and float(row["ttlt_ms"]) - float(row["ttft_ms"]) >= 1_800_000
                    cell[index] = (row["model"], pair, long)
            if set(cell) != set(range(1500)):
                raise ValueError("Incomplete control cell")
            cells[pattern] = cell
    finally:
        csv.field_size_limit(limit)

    lengths = {}
    for pattern, cell in cells.items():
        lengths[pattern] = []
        for index in range(len(cell)):
            model, pair, long = cell[index]
            if pair is None:
                # The same assignment occurs in all four profiles. No reference
                # policy's token counts or wait times enter the substitution.
                matches = observed[index]
                prompt = matches[0][0]
                pair = [prompt, int(median(out for _, out in matches))]
                stats["substituted"] += 1
                if long:
                    pair = [prompt, None]
                    stats["censored"] += 1
            lengths[pattern].append([model, *pair])
    return lengths, {**stats, "sha256": hashes}
