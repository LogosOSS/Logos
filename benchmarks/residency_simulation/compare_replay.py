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


def _check_formula(jobs, field, label):
    """Audit the alternate formula against the build that uses it for routing."""
    for job in jobs:
        forecast = job["estimate_s"]
        # Older first-correction builds only recorded their own estimate and
        # the baseline shadow. An explicit null still means unavailable.
        alternate = job.get(field, forecast if field == "first_s" else None)
        if forecast == alternate:
            continue
        if None in (forecast, alternate) or not math.isclose(forecast, alternate, rel_tol=1e-12, abs_tol=1e-12):
            raise ValueError(f"{label} formula disagrees with its reference build")


def _check_coverage(rows, reference, *fields):
    for field in fields:
        if any((row.get(field) is None) != (row.get(reference) is None) for row in rows):
            raise ValueError(f"Different forecast coverage for {field}")


def _route_errors(paired, require_first):
    # Compare forecasts only on the candidate's actual decisions. Free runs
    # can acquire different lanes, so their per-job estimates cannot be joined.
    _check_coverage(paired, "estimate_s", "shadow_s")
    if require_first or any("first_s" in row for row in paired):
        _check_coverage(paired, "estimate_s", "first_s")
    groups = {
        "all": _errors(paired),
        "warm": _errors([r for r in paired if r["tier"] == "warm"]),
        "reclaim": _errors([r for r in paired if r["tier"].endswith("_reclaim")]),
        "gt10": _errors([r for r in paired if (r["ttft_s"] or 0) > 10]),
        "same_provider": _errors([r for r in paired if not r["rerouted"]]),
    }
    if any("served_s" in r or "served_shadow_s" in r or "served_first_s" in r for r in paired):
        _check_coverage(paired, "served_s", "served_shadow_s", "served_first_s")
        # The selected worker's pre-admission snapshot can be missing. Retain
        # those requests in the denominator without borrowing the predicted
        # worker's forecast or its queue component.
        groups["served_provider"] = _errors(
            [
                {
                    "estimate_s": r.get("served_s"),
                    "shadow_s": r.get("served_shadow_s"),
                    "first_s": r.get("served_first_s"),
                    **{k: r[k] for k in ("ttft_s", "ttlt_s", "queue_s", "depth", "rerouted")},
                }
                for r in paired
            ]
        )
    return groups


def compare(baseline, candidate, first=None):
    """Match inputs across repetitions, policies and builds before aggregating."""
    builds = {"base": baseline, "candidate": candidate}
    if first is not None:
        builds["first"] = first
    if not baseline or any(len(folders) != len(baseline) for folders in builds.values()):
        raise ValueError("Expected paired repetitions")
    reference = {}
    metrics = {(build, policy): [] for build in builds for policy in POLICIES}
    paired = []
    for build, folders in builds.items():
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
                    _check_formula(jobs, "shadow_s", "Shadow")
                elif build == "first":
                    _check_formula(jobs, "first_s", "First")
                elif policy == "demand":
                    paired.extend(jobs)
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
        "same_demand_routes": _route_errors(paired, first is not None),
    }


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--baseline", type=Path, nargs="+", required=True)
    parser.add_argument("--first", type=Path, nargs="+", help="Free runs with only the first correction")
    parser.add_argument("--candidate", type=Path, nargs="+", required=True)
    args = parser.parse_args()
    print(json.dumps(compare(args.baseline, args.candidate, args.first), indent=2, allow_nan=False))
