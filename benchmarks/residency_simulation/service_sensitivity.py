"""Optional first-token service model from idle arrivals in the paper's Sleep-LRU control."""

from __future__ import annotations

import csv
import hashlib
import json
import math
import random
from bisect import bisect_right
from collections import defaultdict
from datetime import datetime
from itertools import combinations
from pathlib import Path
from statistics import NormalDist, median

from .paper_metrics import SCENARIOS
from .paper_replay import PATTERNS


def _idle_samples(timeline, requests):
    # Bracket dispatch on the same physical copy. Two nodes may report the
    # same model a few milliseconds apart, with different occupancy.
    history = defaultdict(lambda: defaultdict(dict))
    for row in timeline:
        key = row["node"], row["lane_id"], row["pid"]
        free = not row["transition"] and not float(row["queue_waiting"] or 0)
        state = row["runtime_state"]
        idle = free and state == "loaded" and not float(row["active_requests"] or 0)
        ready = free and state in ("loaded", "running")
        history[row["model"]][key][float(row["t_utc_epoch"])] = idle, ready
    traces = {m: [(sorted(h), h) for h in copies.values()] for m, copies in history.items()}
    for row in requests:
        if row["status_code"] != "200" or row["error"] or row["warmth_state"] != "0" or not row["tpot_ms"]:
            continue
        sent = datetime.fromisoformat(row["sent_at"]).timestamp()
        for times, states in traces.get(row["model"], ()):
            pos = bisect_right(times, sent)
            if 0 < pos < len(times):
                before, after = times[pos - 1], times[pos]
                if sent - before <= 3 and after - sent <= 3 and states[before][0] and states[after][1]:
                    yield row["model"], int(row["prompt_tokens"]), float(row["ttft_ms"]) / 1000
                    break


def _fit(samples):
    """Constrained Theil-Sen line and robust spread of the log residuals."""
    if len({x for x, _ in samples}) < 2 or any(x <= 0 or not 0 < y < math.inf for x, y in samples):
        raise ValueError("Invalid or insufficient idle timing samples")
    slope = max(0, median((y - v) / (x - u) for (x, y), (u, v) in combinations(samples, 2) if x != u))
    offset = median(y - slope * x for x, y in samples)
    if offset < 0:
        offset, slope = 0, median(y / x for x, y in samples)
    spread = median(abs(math.log(y / (offset + slope * x))) for x, y in samples) / NormalDist().inv_cdf(0.75)
    return offset, slope, spread


def calibrate_lru(results: Path) -> dict:
    root = results / "seed42"
    manifest = json.loads((root / "SHA256SUMS.json").read_text())
    samples = defaultdict(list)
    previous = csv.field_size_limit(1 << 24)
    try:
        for pattern in PATTERNS:
            cell = root / "cells" / SCENARIOS["lru"] / pattern
            timeline, requests = cell / "lane_timeline.csv", cell / "results_detailed.csv"
            for path in (timeline, requests):
                with path.open("rb") as source:
                    if hashlib.file_digest(source, "sha256").hexdigest() != manifest[path.relative_to(root).as_posix()]:
                        raise ValueError("LRU calibration checksum mismatch")
            with timeline.open(newline="") as lanes, requests.open(newline="") as jobs:
                for model, prompt, seconds in _idle_samples(csv.DictReader(lanes), csv.DictReader(jobs)):
                    samples[model].append((prompt, seconds))
    finally:
        csv.field_size_limit(previous)
    return {model: _fit(values) for model, values in samples.items()}


def sample_service(data, calibration):
    """One draw per arrival, independent of policy, routing and response length."""
    rng = random.Random(921007 + data["seed"])
    for jobs in data["patterns"]:
        for job in jobs:
            offset, slope, spread = calibration[job["model"]]
            job["service_first_s"] = (offset + slope * job["prompt_tokens"]) * math.exp(rng.gauss(0, spread))
