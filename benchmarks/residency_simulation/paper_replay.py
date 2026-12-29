"""Reproduce the historical synthetic comparison without starting any Logos services."""

from __future__ import annotations

import argparse
import csv
import hashlib
import json
import logging
import random
from pathlib import Path

from e2e.harness.paper_workload import PAPER_CONTEXT, build_paper_schedule

from .paper_calibration import calibrate, control_lengths
from .paper_metrics import SCENARIOS, reference, summarize, summarize_profiles
from .paper_runtime import RUNTIME_SHA256, historical_runtime
from .paper_simulation import Simulation, warmup

PATTERNS = ("burst", "poisson", "sequential", "mixed")
SEEDS = (42, 43, 44)


def schedules(profile, seed, stress):
    result = {}
    for pattern in PATTERNS:
        schedule = build_paper_schedule(pattern, seed, profile)
        if stress:
            # Keep all unaffected draws fixed. Only the extra censored streams
            # in this sensitivity run are imputed to their context window.
            rng = random.Random(f"long-decodes:{seed}")
            for job in sorted(schedule, key=lambda j: j["index"]):
                model = job["model"]
                missing = profile["provenance"]["long_censored"][model]
                total = len(profile["models"][model]["pairs"]) + missing
                if rng.random() < missing / total:
                    job["output_tokens"] = PAPER_CONTEXT[model] - job["prompt_tokens"]
                    job["context_limit"] = True
        result[pattern] = schedule
    return result


def compare_inputs(schedule, rows):
    expected = {j["index"] + 1: j for j in schedule}
    if {r["index"] for r in rows} != expected.keys() or len(rows) != len(schedule):
        raise ValueError("Missing or repeated reference rows")
    lags = []
    for row in rows:
        scheduled = expected[row["index"]]
        if scheduled["model"] != row["model"]:
            raise ValueError("Model assignment mismatch")
        lags.append(abs(row["arrival_s"] - scheduled["arrival_s"]))
    return max(lags)


def run_seed(runtime, root, profile, seed, mode):
    inputs = schedules(profile, seed, mode == "long")
    placements = {}
    folder = root / "results" / f"seed{seed}"
    checksums = json.loads((folder / "SHA256SUMS.json").read_text())
    for policy, scenario in SCENARIOS.items():
        path = folder / "cells" / scenario / "burst" / "lane_timeline.csv"
        if checksums[str(path.relative_to(folder))] != hashlib.sha256(path.read_bytes()).hexdigest():
            raise ValueError("Warmup checksum mismatch")
        placements[policy] = warmup(path)
    output = {}
    for policy, scenario in SCENARIOS.items():
        placement = mode.removeprefix("control-")
        start = placement if placement in SCENARIOS else policy
        sim = Simulation(runtime, profile, policy, placements[start], report_s=1.0 if mode == "slow" else 0.1)
        cases = {}
        ref_groups, groups = [], []
        for pattern, schedule in inputs.items():
            if cases:
                sim.idle(90)
            jobs, events = sim.run(schedule)
            path = folder / "cells" / scenario / pattern / "results_detailed.csv"
            digest = hashlib.sha256(path.read_bytes()).hexdigest()
            if checksums[str(path.relative_to(folder))] != digest:
                raise ValueError("Reference checksum mismatch")
            rows = reference(root / "results", seed, policy, pattern)
            cases[pattern] = {
                "paper_schedule_sha256": hashlib.sha256(json.dumps(schedule, sort_keys=True).encode()).hexdigest(),
                "reference_sha256": digest,
                "max_abs_arrival_delta_s": compare_inputs(schedule, rows),
                "reference": summarize(rows),
                "simulation": summarize(jobs),
                "events": events,
            }
            ref_groups.append(rows)
            groups.append(jobs)
        output[policy] = dict(
            cases=cases, reference=summarize_profiles(ref_groups), simulation=summarize_profiles(groups)
        )
        print(
            seed,
            policy,
            *(
                f"{key}={output[policy]['simulation'][key]:.3f}"
                for key in ["p50", "p95", "p99", "completion_pct", "rps"]
            ),
            flush=True,
        )
    return output


def agreement(runs):
    # Compare within the same seed. A tie in the simulation is not a win.
    results = {}
    for metric in ("p50", "p95", "p99", "completion_pct", "within_10s_pct", "rps"):
        comparisons = []
        cells = []
        for arms in runs.values():

            def matches(data):
                def diff(source):
                    return data["simple"][source][metric] - data["demand"][source][metric]

                return diff("simulation") * diff("reference") > 0

            comparisons.append(matches(arms))
            for pattern in PATTERNS:
                cells.append(matches({p: arm["cases"][pattern] for p, arm in arms.items()}))
        results[metric] = {"seeds": sum(comparisons), "cells": sum(cells)}
    return results


def write_comparison(path, runs):
    """One row per data source per seed and profile, plus seed-pooled estimates."""
    with path.open("w", newline="") as out:
        writer = None
        for seed, arms in runs.items():
            for policy, arm in arms.items():
                for pattern, case in [("pooled", arm), *arm["cases"].items()]:
                    for source in ("reference", "simulation"):
                        row = {"seed": seed, "policy": policy, "pattern": pattern, "source": source, **case[source]}
                        if writer is None:
                            writer = csv.DictWriter(out, fieldnames=list(row))
                            writer.writeheader()
                        writer.writerow(row)


def validate_controls(root, profile):
    for seed in SEEDS:
        checksums = json.loads((root / f"seed{seed}/SHA256SUMS.json").read_text())
        if seed == 42:
            scope = profile["provenance"]["sha256"]
            if (
                scope["model_profiles_calibration.json"]
                != checksums["cells/anontool-nosleep/burst/model_profiles_calibration.json"]
            ):
                raise ValueError("Calibration checksum mismatch")
            for pattern in PATTERNS:
                path = f"{pattern}/results_detailed.csv"
                if scope[path] != checksums[f"cells/anontool-nosleep/{path}"]:
                    raise ValueError("Timing sample checksum mismatch")
        if "control_lengths" in profile:
            for pattern, digest in profile["provenance"]["control"][str(seed)]["sha256"].items():
                if digest != checksums[f"cells/anontool-nosleep/{pattern}/results_detailed.csv"]:
                    raise ValueError("Control length checksum mismatch")


def main():
    logging.basicConfig(level=logging.ERROR)
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--package", type=Path, required=True, help="Extracted v3 replication package")
    parser.add_argument("--out", type=Path, required=True)
    parser.add_argument(
        "--mode",
        choices=("observed", "control", "long", "slow", "simple", "demand", "control-simple", "control-demand"),
        default="observed",
        help="Replay pre-traffic placements, NoSleep lengths, long decodes or slower feedback, "
        "or pair every policy on one policy's pre-traffic placements.",
    )
    args = parser.parse_args()
    args.out.mkdir(parents=True, exist_ok=True)
    profile = calibrate(args.package / "results")
    if args.mode.startswith("control"):
        profile["control_lengths"] = {}
        profile["provenance"]["control"] = {}
        for seed in SEEDS:
            lengths, audit = control_lengths(args.package / "results", seed)
            profile["control_lengths"][str(seed)] = lengths
            profile["provenance"]["control"][str(seed)] = audit
    validate_controls(args.package / "results", profile)
    encoded = json.dumps(profile, sort_keys=True).encode()
    profile_name = "control-workload.json" if args.mode.startswith("control") else "paper-workload.json"
    (args.out / profile_name).write_bytes(encoded)
    with historical_runtime(args.package) as runtime:
        runs = {seed: run_seed(runtime, args.package, profile, seed, args.mode) for seed in SEEDS}
    result = dict(
        mode=args.mode,
        runtime_sha256=RUNTIME_SHA256,
        profile_sha256=hashlib.sha256(encoded).hexdigest(),
        runs=runs,
        agreement=agreement(runs),
        seeds_43_44_agreement=agreement({s: runs[s] for s in SEEDS[1:]}),
    )
    (args.out / f"{args.mode}.json").write_text(json.dumps(result, indent=2, allow_nan=False) + "\n")
    write_comparison(args.out / f"{args.mode}.csv", runs)
    print("Simple vs Demand direction matches", result["agreement"])


if __name__ == "__main__":
    main()
