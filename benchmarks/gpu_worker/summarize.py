"""Summarize six AB/BA/AB GPU worker replays and apply the regression gate."""

import argparse
import collections
import gzip
import json
import math
import statistics
from pathlib import Path


def summarize(run):
    times = collections.defaultdict(list)
    windows = collections.defaultdict(list)
    for row in run["samples"]:
        times[row["action"], row["concurrency"]].append(row["us"])
    for row in run["windows"]:
        windows[row["action"], row["concurrency"]].append(row["us"])
    cases = {}
    for (action, concurrency), values in sorted(times.items()):
        values.sort()
        case = f"{action}/c{concurrency}"
        cases[case] = {
            f"p{int(level * 100)}_ms": values[math.ceil(level * len(values)) - 1] / 1000 for level in (0.50, 0.95, 0.99)
        }
        total = sum(windows[action, concurrency]) / 1e6
        cases[case].update(samples=len(values), requests_per_second=len(values) / total)
    return cases


def collect(inputs, out):
    out.mkdir(parents=True, exist_ok=True)
    parsed = [json.loads(p.read_text()) for p in inputs]
    samples = []
    rounds = []
    stats = {"python": [], "go": []}
    for number, (impl, run) in enumerate(zip(("python", "go", "go", "python", "python", "go"), parsed, strict=True), 1):
        for kind in ("samples", "windows"):
            for row in run[kind]:
                samples.append({"round": number, "impl": impl, "kind": kind, **row})
        cases = summarize(run)
        stats[impl].append(cases)
        rounds.append(
            {k: v for k, v in run.items() if k not in ("samples", "windows", "actions")}
            | {"impl": impl, "round": number, "cases": cases}
        )
    with (out / "samples.jsonl.gz").open("wb") as file, gzip.GzipFile(fileobj=file, mode="wb", mtime=0) as writer:
        for record in samples:
            writer.write((json.dumps(record, separators=(",", ":")) + "\n").encode())
    medians = {}
    failures = []
    for case in sorted(stats["python"][0]):
        median = {
            impl: {
                metric: statistics.median(r[case][metric] for r in runs)
                for metric in ("p50_ms", "p95_ms", "p99_ms", "requests_per_second")
            }
            for impl, runs in stats.items()
        }
        medians[case] = median
        # Starting and stopping a whole process provide single observations per
        # run. Display these separately from statistically meaningful percentiles.
        if stats["python"][0][case]["samples"] == 1:
            continue
        a, b = median["python"], median["go"]
        for metric in ("p95_ms", "p99_ms"):
            if b[metric] > a[metric] * 1.1 and b[metric] - a[metric] > 1:
                failures.append(f"{case} {metric}")
        if b["requests_per_second"] < a["requests_per_second"] * 0.9:
            failures.append(f"{case} throughput")
    for metric in ("cpu_seconds_pid1", "rss_kib_pid1", "peak_rss_kib_pid1"):
        medians[metric] = {impl: statistics.median(r[metric] for r in rounds if r["impl"] == impl) for impl in stats}
    (out / "comparison.json").write_text(
        json.dumps({"rounds": rounds, "medians": medians, "regressions": failures}, indent=2) + "\n"
    )
    return failures


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path, required=True)
    parser.add_argument("inputs", nargs=6, type=Path, help="Raw runs in Python, Go, Go, Python, Python, Go order")
    args = parser.parse_args()
    regressions = collect(args.inputs, args.out)
    if regressions:
        raise SystemExit("Regressions: " + ", ".join(regressions))
