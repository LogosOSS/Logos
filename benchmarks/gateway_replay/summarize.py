"""Summarize matched requests and report the variation between complete replay rounds."""

import argparse
import json
import math
import statistics
from pathlib import Path

SCENARIOS = ("peak", "stress")
METRICS = ("e2e_ms", "overhead_ms", "first_ms")


def percentiles(values):
    values = sorted(values)
    return [round(values[math.ceil(len(values) * p) - 1], 3) for p in (0.50, 0.95, 0.99)]


def summarize(directory):
    checks = [json.loads(line) for line in (directory / "checks.jsonl").read_text().splitlines()]
    if not all(check["ledger"]["pass"] for check in checks):
        raise ValueError("Ledger or client parity failed")
    report = {}
    for scenario in SCENARIOS:
        measurements = [check for check in checks if check["scenario"] == scenario]
        groups = {}
        results = {}
        for variant in ("java", "go"):
            variant_checks = [check for check in measurements if check["variant"] == variant]
            group = {}
            rounds = []
            for check in variant_checks:
                rep = check["round"]
                path = directory / f"{rep}-{variant}-{scenario}.jsonl"
                rows = [json.loads(line) for line in path.read_text().splitlines()]
                for row in rows:
                    key = (rep, row["id"])
                    if key in group or not row["ok"] or row["variant"] != variant or row["scenario"] != scenario:
                        raise ValueError(f"Invalid sample in {path}")
                    group[key] = row
                rounds.append(
                    {
                        "round": rep,
                        "percentiles_ms": check["percentiles_ms"],
                        "cloud_phases_ms": check["stages"]["success_timing_p50_p95_p99"],
                        "cloud_rows": check["ledger"]["observed_rows"],
                        "cpu_s_per_1000": check["cpu_s_per_1000"],
                        "rss_mib": check["gateway_rss_mib"],
                    }
                )
            groups[variant] = group
            results[variant] = {
                "requests": len(group),
                "verified_cloud_rows": sum(r["cloud_rows"] for r in rounds),
                "percentiles_ms": {metric: percentiles(row[metric] for row in group.values()) for metric in METRICS},
                "cpu_s_per_1000": round(statistics.mean(r["cpu_s_per_1000"] for r in rounds), 3),
                "median_rss_mib": round(statistics.median(r["rss_mib"] for r in rounds), 2),
                "rounds": rounds,
            }
        java, go = groups["java"], groups["go"]
        if not java or java.keys() != go.keys():
            raise ValueError("Comparison requires the same workload and rounds for each gateway")
        signature = ("api", "stream", "cloud", "input_tokens", "output_tokens", "expected_status")
        for key in java:
            if any(java[key][field] != go[key][field] for field in signature):
                raise ValueError(f"Mismatched workload: {key}")
        results["paired_go_minus_java_ms"] = {
            metric: percentiles(go[k][metric] - java[k][metric] for k in java) for metric in METRICS
        }
        report[scenario] = results
    return report


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("directory", type=Path)
    print(json.dumps(summarize(parser.parse_args().directory), indent=2))
