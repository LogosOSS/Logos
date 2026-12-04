"""Build the paired benchmark summary and fail on material latency regressions."""

import argparse
import gzip
import json
import statistics
from pathlib import Path


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("rounds", type=Path)
    parser.add_argument("out", type=Path)
    args = parser.parse_args()
    args.out.mkdir(parents=True, exist_ok=True)
    records = []
    with gzip.open(args.out / "samples.jsonl.gz", "wt", encoding="utf-8") as samples:
        for record_path in sorted(args.rounds.glob("*.json")):
            record = json.loads(record_path.read_text())
            labels = {key: record[key] for key in ("arm", "round", "mode")}
            with gzip.open(record_path.with_suffix(".jsonl.gz"), "rt", encoding="utf-8") as source:
                for line in source:
                    samples.write(json.dumps({**labels, **json.loads(line)}, separators=(",", ":")) + "\n")
            records.append(record)

    report = {}
    regressions = []
    for mode in ("local", "cloud"):
        for scenario in ("serial", "concurrent"):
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
                    "elapsed_ms": {
                        p: statistics.median(r["elapsed_ms"][p] for r in rows) for p in ("p50", "p95", "p99")
                    },
                    "sse_first_event_ms": {
                        p: statistics.median(r["sse_first_event_ms"][p] for r in rows) for p in ("p50", "p95", "p99")
                    },
                    **{
                        k: statistics.median(r[k] for r in rows)
                        for k in ("requests_per_second", "cpu_s_per_1000", "rss_mib")
                    },
                }
            for field in ("elapsed_ms", "sse_first_event_ms"):
                for percentile in ("p95", "p99"):
                    baseline = metrics["python"][field][percentile]
                    candidate = metrics["go"][field][percentile]
                    if candidate > baseline * 1.10 and candidate > baseline + 1.0:
                        regressions.append(f"{mode}/{scenario}/{field}/{percentile}")
            report[f"{mode}/{scenario}"] = metrics

    result = {"median_of_rounds": report, "latency_regressions": regressions, "rounds": records}
    (args.out / "comparison.json").write_text(json.dumps(result, indent=2) + "\n")
    if regressions:
        raise SystemExit("Latency regression: " + ", ".join(regressions))


if __name__ == "__main__":
    main()
