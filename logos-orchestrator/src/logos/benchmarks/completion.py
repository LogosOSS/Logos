"""Capture the concrete measurement and parameter changes behind a completion notification."""

from logos.benchmarks.configuration import SPECULATIVE_LABELS
from logos.benchmarks.optimization import SELECTION_POLICY, complete, eligible, median_latency, p95_latency, rate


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
    return {
        "benchmark_id": selected["id"],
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


def latency_comparison(payload):
    parts = []
    for field, label in (("median_latency_ms", "Median"), ("p95_latency_ms", "p95")):
        before, after = payload.get(f"baseline_{field}"), payload.get(field)
        if before is not None and after is not None:
            parts.append(f"{label} {before:g} → {after:g} ms")
    return ", ".join(parts)


def description(payload):
    """Describe only captured changes, without inferring missing settings."""
    benchmark = payload.get("benchmark_id")
    if not benchmark:
        return ""
    changes = []
    for item in payload.get("changes", []):
        parameter, before, after = item["parameter"], item["before"], item["after"]
        if parameter == "enable_prefix_caching":
            states = {True: "Enabled", False: "Disabled"}
            changes.append(
                f"Prefix caching: {states.get(before, 'Not reported')} → {states.get(after, 'Not reported')}"
            )
        elif parameter == "speculative_config":
            earlier = SPECULATIVE_LABELS.get(before or "", "Custom")
            later = SPECULATIVE_LABELS.get(after, "Custom")
            changes.append(f"Speculative decoding: {earlier} → {later}")
        else:
            changes.append(f"{parameter}: {before if before is not None else 'auto'} → {after}")
    change_summary = " · ".join(changes)
    comparison = ""
    if payload.get("selection_policy") == SELECTION_POLICY:
        if latency := latency_comparison(payload):
            comparison = f" {latency} (baseline → result)."
    elif (baseline := payload.get("baseline_throughput")) and (throughput := payload.get("throughput")):
        gain = (throughput / baseline - 1) * 100
        comparison = f" {throughput:.1f} tok/s ({gain:+.1f}% vs. the same-round baseline of {baseline:.1f} tok/s)."
    return f" Benchmark #{benchmark}.{comparison} " + (change_summary + "." if changes else "No parameter changes.")


def status_description(status):
    """Explain interrupted executions without presenting recovery as benchmark completion."""
    return {
        "interrupted_recovered": "Benchmark interrupted; worker configuration recovered",
        "interrupted_recovery": "Benchmark interrupted; worker recovery in progress",
        "recovery_required": "Benchmark interrupted; worker recovery requires attention",
        "interrupted": "Benchmark interrupted",
        "completed": "Benchmark completed",
        "capacity_deferred": "Benchmark deferred pending GPU capacity",
    }.get(status, status.replace("_", " ").capitalize())


def notification_message(payload):
    """Describe the night's outcome, including recovery and the measured result."""
    status = payload["status"]
    if status == "adoption_failed":
        settings = [
            f"{label} {payload['parameters'][key]}"
            for key, label in (
                ("max_num_seqs", "Max sequences"),
                ("max_num_batched_tokens", "Max batched tokens"),
                ("kv_cache_dtype", "KV cache dtype"),
            )
            if key in payload["parameters"]
        ]
        parameters = payload["parameters"]
        if "enable_prefix_caching" in parameters:
            settings.append("Prefix caching " + ("on" if parameters["enable_prefix_caching"] else "off"))
        if "speculative_config" in parameters:
            settings.append(
                "Speculative decoding " + SPECULATIVE_LABELS.get(parameters["speculative_config"], "Custom")
            )
        benchmark = payload["benchmark_id"]
        if payload.get("selection_policy") == SELECTION_POLICY:
            measurement = latency_comparison(payload) or "Latency unavailable"
            measured = f"{measurement} (baseline #{payload['baseline_id']} → result)."
        else:
            gain = (payload["throughput"] / payload["baseline_throughput"] - 1) * 100
            measured = (
                f"Measured {payload['throughput']:.1f} tok/s ({gain:+.1f}% vs. baseline #{payload['baseline_id']})."
            )
        return "Nightly configuration adoption failed", "\n".join(
            [
                f"{payload['provider_name']} · Benchmark #{benchmark} · {' · '.join(settings)}",
                measured,
                f"Could not apply the improved configuration. {payload['reason'].rstrip('.')}.",
                "Check the nightly report for the status of the rollback.",
            ]
        )
    if status == "capacity_deferred":
        title = "Nightly benchmark deferred"
    else:
        title = "Nightly benchmark interrupted" if status.startswith("interrupted") else "Nightly benchmark finished"
    lines = [
        f"{payload['provider_name']} · {payload['successful_configurations']} successful configurations",
        f"{status_description(status)}.",
    ]
    if reason := payload.get("interruption_reason"):
        lines.append(f"Last interruption: {reason.rstrip('.')}.")
    if resumes := payload.get("recovery_resumes"):
        lines.append(f"Retry rounds scheduled after recovery: {resumes}.")
    if payload.get("recovery_retry_limit_reached"):
        lines.append("The nightly retry limit was reached.")
    if adoption := payload.get("production_adoption"):
        lines.append(f"Worker confirmed configuration from benchmark #{adoption['benchmark_id']} on the running lane.")
    else:
        lines.append("Production settings restored.")
    if measurement := description(payload).strip():
        lines.append(measurement)
    return title, "\n".join(lines)
