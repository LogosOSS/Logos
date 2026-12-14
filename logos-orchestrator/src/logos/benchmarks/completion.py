"""Capture the concrete measurement and parameter changes behind a completion notification."""

from logos.benchmarks.optimization import SELECTION_POLICY, complete, eligible, median_latency, p95_latency, rate


def _measured_trial_count(measured, report):
    """Count distinct completed trial measurements, when every success in this round has a known role."""
    measured_ids = {run["id"] for run in measured}
    roles = {}
    for item in report:
        if item.get("status") != "success":
            continue
        benchmark_id, kind = item.get("benchmark_id"), item.get("kind")
        if benchmark_id not in measured_ids or kind not in {"baseline", "trial", "confirmation"}:
            return None
        if roles.setdefault(benchmark_id, kind) != kind:
            return None
    return sum(role == "trial" for role in roles.values())


def result(runs, report):
    """Keep the result from this round, independently of an older optimizer record."""
    successful = {item.get("benchmark_id") for item in report if item.get("status") == "success"}
    measured = [run for run in runs if run["id"] in successful and complete(run)]
    if not measured:
        return {}
    by_id = {run["id"]: run for run in runs}
    adopted = next((item.get("benchmark_id") for item in report if item.get("status") == "adopted"), None)
    selected = next((run for run in measured if run["id"] == adopted), None)
    if selected is None:
        baseline = next(
            (
                by_id[config["baseline_id"]]
                for run in measured
                if (config := run["configuration"].get("nightly") or {}).get("selection_policy") == SELECTION_POLICY
                and config.get("baseline_id") in by_id
            ),
            None,
        )
        if baseline is not None:
            if not eligible(baseline, baseline):
                return {}
            candidates = [
                run
                for run in measured
                if run["id"] != baseline["id"]
                and run["configuration"].get("nightly", {}).get("selection_policy") == SELECTION_POLICY
                and run["configuration"]["nightly"].get("baseline_id") == baseline["id"]
                and eligible(run, baseline)
            ]
            selected = min(
                candidates,
                key=lambda run: (median_latency(run), run["id"]),
                default=baseline if baseline["id"] in successful else None,
            )
            if selected is None:
                return {}
        else:
            # Older rounds stored throughput as their selection objective.
            legacy = [
                run
                for run in measured
                if not run["configuration"].get("nightly", {}).get("selection_policy") and rate(run) is not None
            ]
            if not legacy:
                return {}
            selected = max(legacy, key=lambda run: (rate(run), -run["id"]))
    configuration = selected["configuration"]
    nightly = configuration.get("nightly", {})
    baseline_id = nightly.get("baseline_id")
    baseline = by_id.get(baseline_id)
    before = nightly.get("original") or {}
    changes = [
        {"parameter": key, "before": before.get(key), "after": value}
        for key, value in (nightly.get("parameters") or {}).items()
        if value != before.get(key)
    ]
    trial_count = _measured_trial_count(measured, report)
    return {
        "benchmark_id": selected["id"],
        **({"measured_trial_count": trial_count} if trial_count is not None else {}),
        "baseline_id": baseline_id,
        "baseline_throughput": rate(baseline) if baseline else None,
        "workload_id": configuration.get("workload", {}).get("id"),
        "throughput": rate(selected),
        "changes": changes,
        **(
            {
                "selection_policy": SELECTION_POLICY,
                "median_latency_ms": median_latency(selected),
                "p95_latency_ms": p95_latency(selected),
                "baseline_median_latency_ms": median_latency(baseline) if baseline else None,
                "baseline_p95_latency_ms": p95_latency(baseline) if baseline else None,
            }
            if nightly.get("selection_policy") == SELECTION_POLICY
            else {}
        ),
    }
