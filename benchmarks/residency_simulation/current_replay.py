"""Prepare paired inputs for the Go worker replay and summarize its virtual-time results."""

from __future__ import annotations

import argparse
import csv
import hashlib
import json
import math
import statistics
from pathlib import Path

from e2e.harness.paper_workload import PAPER_CONTEXT

from .paper_calibration import calibrate, control_lengths
from .paper_metrics import SCENARIOS, _percentile, summarize_profiles
from .paper_replay import PATTERNS, SEEDS, schedules, validate_controls
from .paper_simulation import warmup

POLICIES = ("simple", "demand")
_OPTIONAL_FORECASTS = (
    "estimate_s",
    "shadow_s",
    "first_s",
    "served_s",
    "served_shadow_s",
    "served_first_s",
    "predicted_queue_s",
)


def _digest(obj):
    return hashlib.sha256(json.dumps(obj, sort_keys=True, allow_nan=False).encode()).hexdigest()


def _initial(folder, policy):
    path = folder / "cells" / SCENARIOS[policy] / "burst" / "lane_timeline.csv"
    checksums = json.loads((folder / "SHA256SUMS.json").read_text())
    with path.open("rb") as source:
        if hashlib.file_digest(source, "sha256").hexdigest() != checksums[str(path.relative_to(folder))]:
            raise ValueError("Warmup checksum mismatch")
    return [
        [{"model": model, "devices": ",".join(map(str, devices)), "awake": awake} for model, devices, awake in lanes]
        for lanes in warmup(path)
    ]


def _placement_seed(seed):
    """Cycle through the three measured placements for independently drawn workloads."""
    return SEEDS[(seed - SEEDS[0]) % len(SEEDS)]


def _inputs(root, workload, start, historical=None, seeds=SEEDS):
    profile = calibrate(root)
    if workload == "control":
        profile["control_lengths"] = {}
        profile["provenance"]["control"] = {}
        for seed in SEEDS:
            lengths, audit = control_lengths(root, seed)
            profile["control_lengths"][str(seed)] = lengths
            profile["provenance"]["control"][str(seed)] = audit
    validate_controls(root, profile)
    models = {model: {**values, "context": PAPER_CONTEXT[model]} for model, values in profile["models"].items()}
    for seed in seeds:
        inputs = schedules(profile, seed, workload == "long")
        folder = root / f"seed{_placement_seed(seed)}"
        for policy in POLICIES:
            if historical is not None:
                cases = historical["runs"][str(seed)][policy]["cases"]
                for pattern in PATTERNS:
                    if _digest(inputs[pattern]) != cases[pattern]["paper_schedule_sha256"]:
                        raise ValueError(f"Different historical schedule for {seed}/{policy}/{pattern}")
            yield {
                "seed": seed,
                "policy": policy,
                "models": models,
                "initial": _initial(folder, policy if start == "observed" else start),
                "patterns": [inputs[name] for name in PATTERNS],
            }


def _validate_results(expected, results, worker_feedback=False):
    """Match jobs by identity, independent of the order in which streams finished."""
    if not isinstance(results, list) or len(results) != len(PATTERNS):
        raise ValueError("Expected one result list per pattern")
    for jobs, rows in zip(expected, results, strict=True):
        pending = {job["index"]: job for job in jobs}
        for row in rows:
            job = pending.pop(row["index"], None)
            fields = ("model", "prompt_tokens", "output_tokens", "context_limit")
            if job is None or any(row[key] != job[key] for key in fields):
                raise ValueError("Unexpected, repeated or changed replay job")
            if row.get("worker_feedback", False) is not worker_feedback:
                raise ValueError("Worker feedback mode mismatch")
            if not math.isclose(row["arrival_s"], job["arrival_s"], rel_tol=0, abs_tol=1e-8):
                raise ValueError("Arrival time mismatch")
            if type(row["ok"]) is not bool or type(row["rerouted"]) is not bool or not isinstance(row["tier"], str):
                raise ValueError("Invalid replay status")
            for key in (*_OPTIONAL_FORECASTS, "ttft_s", "ttlt_s", "queue_s", "depth"):
                value = row.get(key)
                if value is None and (key in _OPTIONAL_FORECASTS or (key == "ttft_s" and not row["ok"])):
                    continue
                if type(value) not in (int, float) or not 0 <= value < math.inf:
                    raise ValueError(f"Invalid {key}")
            if row["ttft_s"] is not None and row["ttft_s"] > row["ttlt_s"]:
                raise ValueError("First token after end of stream")
        if pending:
            raise ValueError("Missing replay jobs")


def _forecast(rows, field, target="ttft_s", prefix=""):
    measured = [row for row in rows if row[target] is not None]
    # The Go queue field defaults to zero even if no prediction was available.
    predictions = [
        row for row in rows if row.get(field) is not None and (target != "queue_s" or row.get("estimate_s") is not None)
    ]
    errors = [row[field] - row[target] for row in predictions if row[target] is not None]
    absolute = sorted(map(abs, errors))
    result = {
        "estimated": len(predictions),
        "paired": len(errors),
        "estimated_pct": 100 * len(predictions) / len(rows) if rows else None,
        "coverage_pct": 100 * len(errors) / len(measured) if measured else None,
        "bias_s": statistics.fmean(errors) if errors else None,
        "signed_p50_s": statistics.median(errors) if errors else None,
        "mae_s": statistics.fmean(absolute) if errors else None,
        "medae_s": _percentile(absolute, 0.50),
        "abs_p95_s": _percentile(absolute, 0.95),
    }
    return {prefix + key: value for key, value in result.items()}


def _errors(rows):
    """Score only observed first tokens. A later interruption retains that observation."""
    return {
        "timeouts": sum(row["ttlt_s"] == 3600 for row in rows),
        "first_tokens": sum(row["ttft_s"] is not None for row in rows),
        "rerouted": sum(row["rerouted"] for row in rows),
        "queue_p95_s": _percentile(sorted(row["queue_s"] for row in rows), 0.95),
        "depth_p95": _percentile(sorted(row["depth"] for row in rows), 0.95),
        **_forecast(rows, "estimate_s"),
        **_forecast(rows, "shadow_s", prefix="shadow_"),
        **_forecast(rows, "first_s", prefix="first_"),
        **_forecast(rows, "predicted_queue_s", "queue_s", prefix="queue_"),
    }


def _tier_rows(labels, rows):
    by_tier = {}
    for row in rows:
        by_tier.setdefault(row["tier"] or "unavailable", []).append(row)
    for tier, group in [("all", rows), *sorted(by_tier.items())]:
        slow = [row for row in group if row["ttft_s"] is not None and row["ttft_s"] > 10]
        for name, subset in [("all", group), ("gt10", slow)]:
            yield {
                **labels,
                "tier": tier,
                "ttft_filter": name,
                "submitted": len(subset),
                "completed": sum(row["ok"] for row in subset),
                **_errors(subset),
            }


def _csv(path, rows):
    with path.open("w", newline="") as out:
        writer = csv.DictWriter(out, fieldnames=list(rows[0]))
        writer.writeheader()
        writer.writerows(rows)


def write_report(folder: Path, workload, start, inputs):
    metrics, tiers, digests = [], [], {}
    for data in inputs:
        seed, policy = data["seed"], data["policy"]
        stem = f"{seed}-{policy}"
        supplied = (folder / f"{stem}.in.json").read_bytes()
        if json.loads(supplied) != data:
            raise ValueError(f"Replay input mismatch for {stem}")
        raw = (folder / f"{stem}.out.json").read_bytes()
        results = json.loads(raw)
        _validate_results(data["patterns"], results, data.get("worker_feedback", False))
        digests[stem] = {
            "input_sha256": hashlib.sha256(supplied).hexdigest(),
            "output_sha256": hashlib.sha256(raw).hexdigest(),
            "paper_schedule_sha256": dict(zip(PATTERNS, map(_digest, data["patterns"]), strict=True)),
        }
        cases = [(name, [group]) for name, group in zip(PATTERNS, results, strict=True)]
        for pattern, groups in [("pooled", results), *cases]:
            labels = {
                "workload": workload,
                "start": start,
                "seed": seed,
                "placement_seed": _placement_seed(seed),
                "policy": policy,
                "pattern": pattern,
            }
            rows = [row for group in groups for row in group]
            stats = summarize_profiles(groups)
            slow = sum(row["ok"] and row["ttft_s"] > 10 for row in rows)
            metrics.append(
                {
                    **labels,
                    **stats,
                    "failures": len(rows) - stats["completed"],
                    "ttft_gt_10s": slow,
                    "ttft_gt_10s_pct": 100 * slow / stats["completed"] if stats["completed"] else None,
                    **_errors(rows),
                }
            )
            tiers.extend(_tier_rows(labels, rows))
    report = {
        "synthetic": True,
        "digests": digests,
        "definitions": {
            "errors": "Estimate minus observed first-token time in seconds, including later interrupted streams.",
            "estimated_pct": "Estimates per 100 submissions.",
            "coverage_pct": "Paired observations per 100 measured first tokens.",
            "shadow": "Baseline forecast on the same routing decisions.",
            "first": "Optional forecast from the first correction on the same routing decisions.",
            "queue": "Predicted queue minus actual queue time for requests with an estimate.",
            "timeouts": "Requests ending at the 3600-second deadline, including unscored requests.",
            "ttft_gt_10s_pct": "Completed requests above 10 seconds per 100 completions.",
            "gt10": "Tier breakdown restricted to all measured first tokens above 10 seconds.",
        },
        "metrics": metrics,
        "tiers": tiers,
    }
    (folder / "current.json").write_text(json.dumps(report, indent=2, allow_nan=False) + "\n")
    _csv(folder / "current.csv", metrics)
    _csv(folder / "current-tiers.csv", tiers)


def _parse_args(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--package", type=Path, required=True, help="Extracted v3 replication package")
    parser.add_argument("--out", type=Path, required=True)
    parser.add_argument("--serial-prefill", action="store_true", help="Serialize prompt processing on each lane")
    parser.add_argument(
        "--worker-feedback",
        action="store_true",
        help="Separate occupancy updates from 15 s telemetry and use the 30-minute idle policy",
    )
    parser.add_argument("--workload", choices=("control", "observed", "long"), default="control")
    parser.add_argument("--start", choices=(*POLICIES, "observed"), default="simple")
    parser.add_argument(
        "--seed",
        type=int,
        action="append",
        help="Repeat to select seeds (default 42, 43, 44). New seeds cycle through the three archived placements.",
    )
    parser.add_argument("--historical", type=Path, help="Verify every schedule against a paper_replay JSON")
    action = parser.add_mutually_exclusive_group(required=True)
    action.add_argument("--prepare", action="store_true")
    action.add_argument("--summarize", action="store_true")
    args = parser.parse_args(argv)
    args.seed = args.seed or SEEDS
    if len(set(args.seed)) != len(args.seed):
        parser.error("Provide each --seed only once")
    if set(args.seed).difference(SEEDS) and (
        args.workload == "control" or args.start == "observed" or args.historical is not None
    ):
        parser.error("New seeds require --workload observed or long and --start simple or demand without --historical")
    return args


def main():
    args = _parse_args()
    historical = json.loads(args.historical.read_text()) if args.historical else None
    inputs = list(_inputs(args.package / "results", args.workload, args.start, historical, args.seed))
    if args.worker_feedback:
        for data in inputs:
            data["worker_feedback"] = True
    if args.serial_prefill:
        for data in inputs:
            for model in data["models"].values():
                model["serial_prefill"] = True
    if args.prepare:
        args.out.mkdir(parents=True, exist_ok=True)
        for data in inputs:
            path = args.out / f"{data['seed']}-{data['policy']}.in.json"
            path.write_text(json.dumps(data, allow_nan=False) + "\n")
    else:
        write_report(args.out, args.workload, args.start, inputs)


if __name__ == "__main__":
    main()
