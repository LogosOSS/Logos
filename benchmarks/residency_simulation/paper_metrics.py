"""Client-side latency and completion metrics for the four paper profiles."""

from __future__ import annotations

import csv
import math
from collections.abc import Iterable
from datetime import datetime
from pathlib import Path

SCENARIOS = {"demand": "anontool-sleep", "simple": "anontool-sleep-simple", "lru": "anontool-sleep-lru"}
_DEADLINE_S = 3600.0


def reference(root: Path, seed: int, policy: str, pattern: str) -> list[dict]:
    """Load one historical cell, retaining only timing, outcome, token count and model."""
    if pattern not in ("burst", "mixed", "poisson", "sequential"):
        raise ValueError(f"Unknown arrival pattern {pattern}")
    candidates = [root / f"seed{seed}", root / f"full-seed{seed}", *root.glob(f"full-seed{seed}-*")]
    folders = [folder for folder in candidates if (folder / "cells").is_dir()]
    if not folders:
        raise FileNotFoundError(f"No export for seed {seed} in {root}")
    if len(folders) != 1:
        raise ValueError(f"Ambiguous exports for seed {seed} in {root}")
    path = folders[0] / "cells" / SCENARIOS[policy] / pattern / "results_detailed.csv"
    # Long responses exceed the CSV module's default field limit. Discard them
    # immediately and restore the process-wide setting even on parse errors.
    limit = csv.field_size_limit()
    rows = []
    seen = set()
    try:
        csv.field_size_limit(max(limit, 1 << 20))
        with path.open(encoding="utf-8", newline="") as source:
            for record in csv.DictReader(source):
                if record["request_id"] in seen:
                    raise ValueError(f"Duplicate request in {path}")
                seen.add(record["request_id"])
                rows.append(
                    {
                        "index": int(record["request_id"].rsplit("-", 1)[-1]),
                        "ok": 200 <= int(float(record["status_code"] or 0)) < 300 and not record["error"].strip(),
                        "ttft_s": float(record["ttft_ms"]) / 1000 if record["ttft_ms"] else None,
                        "ttlt_s": float(record["ttlt_ms"]) / 1000,
                        "arrival_s": datetime.fromisoformat(record["sent_at"].replace("Z", "+00:00")),
                        "output_tokens": int(float(record["completion_tokens"] or 0)),
                        "model": record["model"],
                    }
                )
    finally:
        csv.field_size_limit(limit)
    if not rows:
        raise ValueError(f"No requests in {path}")
    first = min(row["arrival_s"] for row in rows)
    for row in rows:
        row["arrival_s"] = (row["arrival_s"] - first).total_seconds()
    return rows


def _percentile(ordered: list[float], q: float) -> float | None:
    if not ordered:
        return None
    pos = (len(ordered) - 1) * q
    lower = math.floor(pos)
    return ordered[lower] + (ordered[math.ceil(pos)] - ordered[lower]) * (pos - lower)


def summarize(rows: list[dict]) -> dict:
    """Summarize a single profile from the first dispatch to the final outcome."""
    return summarize_profiles([rows])


def summarize_profiles(profiles: Iterable[list[dict]]) -> dict:
    """Pool requests for percentiles and sum independent profile durations for rates."""
    elapsed = 0.0
    submitted = tokens = 0
    first, last = [], []
    for rows in profiles:
        if not rows:
            continue
        submitted += len(rows)
        for row in rows:
            arrival, ttft, ttlt = row["arrival_s"], row["ttft_s"], row["ttlt_s"]
            if not math.isfinite(arrival) or not math.isfinite(ttlt) or ttlt < 0:
                raise ValueError("Invalid request timing")
            if row["ok"]:
                if ttft is None or not 0 <= ttft <= ttlt:
                    raise ValueError("Missing or invalid first-token time for a completed response")
                first.append(ttft)
                last.append(ttlt)
                tokens += row["output_tokens"]
        end = max(row["arrival_s"] + row["ttlt_s"] for row in rows)
        elapsed += end - min(row["arrival_s"] for row in rows)
    first.sort()
    last.sort()
    completed = len(first)
    # Incomplete streams miss the SLO even if a token arrived before failure.
    penalized = sorted(first + [_DEADLINE_S] * (submitted - completed))
    return {
        "submitted": submitted,
        "completed": completed,
        "completion_pct": 100 * completed / submitted if submitted else None,
        "p50": _percentile(first, 0.50),
        "p95": _percentile(first, 0.95),
        "p99": _percentile(first, 0.99),
        "all_p99": _percentile(penalized, 0.99),
        "ttlt_p50": _percentile(last, 0.50),
        "ttlt_p95": _percentile(last, 0.95),
        "within_10s_pct": 100 * sum(t <= 10 for t in first) / submitted if submitted else None,
        "elapsed_s": elapsed,
        "rps": completed / elapsed if elapsed else None,
        "output_tps": tokens / elapsed if elapsed else None,
    }
