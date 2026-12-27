"""Compare the manual benchmark lifecycle over the live worker WebSocket and PostgreSQL."""

import statistics
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent / "orchestrator_native_protocols"))
from compare import main, summarize  # noqa: E402


def summarize_manual(rounds):
    metrics, medians, failures = summarize(rounds)
    # Each fresh process runs one complete job and one cancellation. These are
    # elapsed times per action, with a median across the independent processes.
    for row, metrics_row in zip(rounds, metrics, strict=True):
        metrics_row.update({f"{name}_ms": elapsed / 1e6 for name, elapsed in row["lifecycle_ns"].items()})
    for arm, values in medians.items():
        for name in rounds[0]["lifecycle_ns"]:
            key = f"{name}_ms"
            values[key] = statistics.median(row[key] for row in metrics if row["arm"] == arm)
    if "reference" in medians and "candidate" in medians:
        for name in rounds[0]["lifecycle_ns"]:
            key = f"{name}_ms"
            reference = medians["reference"][key]
            if medians["candidate"][key] > max(1.1 * reference, reference + 1):
                failures.append(key)
    return metrics, medians, failures


if __name__ == "__main__":
    main(workload=HERE / "manual_client.py", summarize_rounds=summarize_manual)
