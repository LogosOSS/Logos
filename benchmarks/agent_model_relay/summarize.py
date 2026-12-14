"""Build the paired benchmark summary and fail on material latency regressions."""

import argparse
import gzip
import json
import statistics
from pathlib import Path


def check_placement(records):
    keys = ("architecture", "service_cpuset", "fixture_cpuset", "server_cpu", "client_cpu")
    placements = {tuple(row.get(key) for key in keys) for row in records}
    if len(placements) > 1:
        raise ValueError("cannot compare rounds with different architectures or CPU placements")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("rounds", type=Path)
    parser.add_argument("out", type=Path)
    parser.add_argument(
        "--modes", nargs="+", choices=("local", "cloud", "egress"), default=("local", "cloud", "egress")
    )
    args = parser.parse_args()
    args.out.mkdir(parents=True, exist_ok=True)
    records = []
    with gzip.open(args.out / "samples.jsonl.gz", "wt", encoding="utf-8") as samples:
        for record_path in sorted(args.rounds.glob("*.json")):
            record = json.loads(record_path.read_text())
            if record["mode"] not in args.modes:
                continue
            labels = {key: record[key] for key in ("arm", "round", "mode")}
            with gzip.open(record_path.with_suffix(".jsonl.gz"), "rt", encoding="utf-8") as source:
                for line in source:
                    samples.write(json.dumps({**labels, **json.loads(line)}, separators=(",", ":")) + "\n")
            records.append(record)

    report = {}
    regressions = []
    throughput_regressions = []
    for mode in args.modes:
        check_placement(row for row in records if row["mode"] == mode)
        scenarios = ("denied", "connect", "transfer") if mode == "egress" else ("serial", "concurrent")
        if mode == "egress" and any(
            row["scenario"] == "transfer-independent" for record in records for row in record["measurements"]
        ):
            scenarios += ("transfer-independent",)
        time_fields = ("elapsed_ms",) if mode == "egress" else ("elapsed_ms", "sse_first_event_ms")
        for scenario in scenarios:
            metrics = {}
            for arm in ("python", "go"):
                pairs = sorted(
                    (r for r in records if r["arm"] == arm and r["mode"] == mode and r["round"] > 0),
                    key=lambda r: r["round"],
                )
                if [r["round"] for r in pairs] != [1, 2, 3]:
                    raise ValueError(f"{mode}/{arm} requires rounds 1, 2, 3")
                rows = [next(m for m in r["measurements"] if m["scenario"] == scenario) for r in pairs]
                metrics[arm] = {
                    **{
                        field: {p: statistics.median(r[field][p] for r in rows) for p in ("p50", "p95", "p99")}
                        for field in time_fields
                    },
                    **(
                        {"mib_per_second": statistics.median(r["mib_per_second"] for r in rows)}
                        if scenario.startswith("transfer")
                        else {}
                    ),
                    **{
                        k: statistics.median(r[k] for r in rows)
                        for k in ("requests_per_second", "cpu_s_per_1000", "rss_mib")
                    },
                }
            for field in time_fields:
                for percentile in ("p95", "p99"):
                    baseline = metrics["python"][field][percentile]
                    candidate = metrics["go"][field][percentile]
                    if candidate > baseline * 1.10 and candidate > baseline + 1.0:
                        regressions.append(f"{mode}/{scenario}/{field}/{percentile}")
            if metrics["go"]["requests_per_second"] < 0.9 * metrics["python"]["requests_per_second"]:
                throughput_regressions.append(f"{mode}/{scenario}/requests_per_second")
            report[f"{mode}/{scenario}"] = metrics

    result = {
        "median_of_rounds": report,
        "latency_regressions": regressions,
        "throughput_regressions": throughput_regressions,
        "rounds": records,
    }
    (args.out / "comparison.json").write_text(json.dumps(result, indent=2) + "\n")
    if regressions or throughput_regressions:
        raise SystemExit("Regression: " + ", ".join(regressions + throughput_regressions))


if __name__ == "__main__":
    main()
