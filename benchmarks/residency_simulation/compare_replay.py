"""Audit paired Go replays and separate forecast errors from free scheduling outcomes."""

from __future__ import annotations

import argparse
import hashlib
import json
import math
from pathlib import Path
from statistics import median

from .current_replay import POLICIES, _errors

_METRICS = (
    "p50",
    "p95",
    "p99",
    "completion_pct",
    "within_10s_pct",
    "rps",
    "output_tps",
    "bias_s",
    "mae_s",
    "medae_s",
    "abs_p95_s",
)


def _read(folder):
    report = json.loads((folder / "current.json").read_text())
    rows = {(r["seed"], r["policy"]): r for r in report["metrics"] if r["pattern"] == "pooled"}
    if not rows or len(rows) != len(report["digests"]):
        raise ValueError("Incomplete seed summaries")
    for seed, policy in rows:
        stem = f"{seed}-{policy}"
        for suffix, key in (("in", "input_sha256"), ("out", "output_sha256")):
            path = folder / f"{stem}.{suffix}.json"
            with path.open("rb") as source:
                if hashlib.file_digest(source, "sha256").hexdigest() != report["digests"][stem][key]:
                    raise ValueError(f"Stale summary for {path}")
    return report["digests"], rows


def compare(baseline, candidate):
    """Match inputs across repetitions, policies and builds before aggregating."""
    if len(baseline) != len(candidate) or not baseline:
        raise ValueError("Expected paired repetitions")
    reference = {}
    metrics = {(build, policy): [] for build in ("base", "candidate") for policy in POLICIES}
    paired = []
    for build, folders in (("base", baseline), ("candidate", candidate)):
        for folder in folders:
            digests, rows = _read(folder)
            inputs = {key: value["input_sha256"] for key, value in digests.items()}
            if not reference:
                reference = inputs
                for seed in {s for s, _ in rows}:
                    left, right = [json.loads((folder / f"{seed}-{policy}.in.json").read_text()) for policy in POLICIES]
                    if any(left[k] != right[k] for k in ("patterns", "initial", "models")):
                        raise ValueError("Unpaired policy inputs")
            if reference != inputs:
                raise ValueError("Input mismatch across builds or repetitions")
            for (seed, policy), row in rows.items():
                metrics[build, policy].append(row)
                patterns = json.loads((folder / f"{seed}-{policy}.out.json").read_text())
                jobs = [job for pattern in patterns for job in pattern]
                if build == "base":
                    for job in jobs:
                        forecast, shadow = job["estimate_s"], job.get("shadow_s")
                        if forecast == shadow:
                            continue
                        if None in (forecast, shadow) or not math.isclose(
                            forecast, shadow, rel_tol=1e-12, abs_tol=1e-12
                        ):
                            raise ValueError("Shadow formula disagrees with baseline")
                elif policy == "demand":
                    paired.extend(jobs)
    if any((row.get("shadow_s") is None) != (row.get("estimate_s") is None) for row in paired):
        raise ValueError("Different forecast coverage")
    scheduling = {}
    for (build, policy), rows in metrics.items():
        scheduling[f"{build}-{policy}"] = {
            "runs": len(rows),
            "medians": {key: median(r[key] for r in rows) for key in _METRICS},
            "totals": {
                key: sum(r[key] for r in rows) for key in ("submitted", "failures", "timeouts", "estimated", "paired")
            },
        }
    return {
        "scheduling": scheduling,
        "same_demand_routes": {
            "all": _errors(paired),
            "warm": _errors([r for r in paired if r["tier"] == "warm"]),
            "gt10": _errors([r for r in paired if (r["ttft_s"] or 0) > 10]),
            "same_provider": _errors([r for r in paired if not r["rerouted"]]),
        },
    }


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--baseline", type=Path, nargs="+", required=True)
    parser.add_argument("--candidate", type=Path, nargs="+", required=True)
    args = parser.parse_args()
    print(json.dumps(compare(args.baseline, args.candidate), indent=2, allow_nan=False))
