"""Persistent search context and conservative comparisons for one frozen workload."""

import copy
import hashlib
import math
from importlib.metadata import PackageNotFoundError, version

from logos.benchmarks.coding_quality import comparison_issues as coding_quality_issues
from logos.benchmarks.coding_quality import workload_checks
from logos.benchmarks.configuration import ServingOverrides, canonical_kv_cache_dtype
from logos.benchmarks.workloads import canonical

SELECTION_POLICY = "end_to_end_latency_v1"
BATCHING_KEYS = {"max_num_seqs", "max_num_batched_tokens"}
VARIED_KEYS = BATCHING_KEYS | {"kv_cache_dtype", "enable_prefix_caching", "speculative_config"}


def context(current, snapshot, workload, previous):
    """A new workload, serving environment or hardware starts a new fixed reference."""
    runtime = snapshot.get("runtime") or {}
    serving = {key: value for key, value in current.items() if key not in BATCHING_KEYS | {"command"}}
    cache_dtype = canonical_kv_cache_dtype(serving.get("kv_cache_dtype"))
    # Keep the worker's historical representation of the default in the series key.
    serving["kv_cache_dtype"] = "" if cache_dtype == "auto" else cache_dtype
    if not serving.get("speculative_config"):
        serving.pop("speculative_config", None)
    identity = {
        "workload": workload["id"],
        "measurement_engine": "guidellm",
        "serving": serving,
        "devices": runtime.get("devices"),
        "worker_version": runtime.get("version_checksum") or runtime.get("service_version"),
        "profile": {"concurrency": 4, "transport": "streaming", "output_limits": "source_requests"},
    }
    if checks := workload_checks(workload):
        identity["coding_checks"] = checks
    # Device telemetry changes each heartbeat. Only identity/capacity belongs in a series.
    devices = identity["devices"]
    if isinstance(devices, (dict, list)):
        identity["devices"] = [
            {
                key: device.get(key)
                for key in ("uuid", "name", "kind", "index", "total_memory_mb", "memory_total_mb", "total_memory_bytes")
            }
            for device in (devices.get("devices", []) if isinstance(devices, dict) else devices)
        ]
    source_selection = workload.get("source_selection")
    if source_selection:
        identity["source"] = {key: source_selection[key] for key in ("username", "user_id")}
    environment_key = hashlib.sha256(
        canonical({key: value for key, value in identity.items() if key != "workload"}).encode()
    ).hexdigest()
    series_key = hashlib.sha256(canonical(identity).encode()).hexdigest()
    same_series = previous.get("series_key") == series_key
    same_policy = previous.get("selection_policy") == SELECTION_POLICY
    state = copy.deepcopy(previous) if same_series and same_policy else {}
    if same_series and previous.get("production_adoption"):
        # A policy change resets the search, but the previously applied configuration is still deployed.
        state["production_adoption"] = copy.deepcopy(previous["production_adoption"])
    if not same_series and same_policy and source_selection and previous.get("environment_key") == environment_key:
        # A changed cohort can reuse candidate parameters, never an older cohort's measurements or reference.
        state["best_parameters"] = copy.deepcopy(previous.get("best_parameters") or {})
    state["selection_policy"] = SELECTION_POLICY
    state["environment_key"] = environment_key
    state["series_key"] = series_key
    state["workload_id"] = workload["id"]
    if source_selection:
        state["source"] = identity["source"]
    return {
        "state": state,
        "series_key": series_key,
        "reference_id": state.get("reference_id"),
        "workload_id": workload["id"],
        "source_selection": source_selection,
        **({"coding_checks": checks} if checks else {}),
        "workload": {key: workload[key] for key in ("id", "name", "request_count", "provenance")},
    }


def baseline_key(schedule, search, settings, recovery, snapshot, lane):
    """Fingerprint a frozen replay on the original lane in this particular window."""
    runtime = snapshot.get("runtime") or {}
    hardware = runtime.get("devices") or {}
    worker_version = runtime.get("version_checksum")
    if worker_version in (None, "", "unknown"):
        worker_version = runtime.get("service_version")
    config = recovery["lane_config"]
    placement = lane.get("occupied_gpu_devices") or lane.get("effective_gpu_devices") or config.get("gpu_devices")
    devices = hardware.get("devices") or []
    if (
        not settings.workload_id
        or not schedule.get("last_run_date")
        or schedule.get("last_run_window_revision") is None
        or schedule["last_run_window_revision"] != schedule.get("window_revision")
        or not worker_version
        or not lane.get("nightly_vllm_version")
        or not lane.get("nightly_engine_fingerprint")
        or not config.get("vllm_config")
        or not placement
        or not (hardware.get("telemetry_available") or hardware.get("nvidia_smi_available"))
        or not devices
        or hardware.get("degraded_reason")
        or any(
            not device.get("device_id") or not device.get("name") or not _positive(device.get("memory_total_mb"))
            for device in devices
        )
    ):
        return None
    try:
        engine_version = version("guidellm")
    except PackageNotFoundError:
        return None
    identity = {
        "guidellm_version": engine_version,
        "date": str(schedule["last_run_date"]),
        "window_revision": schedule["last_run_window_revision"],
        "series": search["series_key"],
        "replay": settings.model_dump(exclude={"serving_overrides"}),
        "provider": recovery["provider_id"],
        "model": recovery["model"],
        "lane_id": recovery["lane_id"],
        "original_lane_config": config,
        "placement": placement,
        "worker_version": worker_version,
        "worker_started": runtime.get("process_started_at"),
        "vllm_version": lane["nightly_vllm_version"],
        "engine_settings": lane["nightly_engine_fingerprint"],
        "devices": [
            {
                **{key: device.get(key) for key in ("device_id", "name", "kind", "health", "memory_total_mb")},
                "index": (device.get("extra") or {}).get("index"),
                "capability": (device.get("extra") or {}).get("compute_capability"),
            }
            for device in devices
        ],
    }
    return hashlib.sha256(canonical(identity).encode()).hexdigest()


def reusable_baseline(run, search, settings, current):
    """Recheck the recorded reference itself before skipping a measurement."""
    if not run or not search.get("baseline_key"):
        return False
    config = run["configuration"]
    nightly = config.get("nightly") or {}
    return (
        nightly.get("baseline_key") == search["baseline_key"]
        and nightly.get("baseline_id") == run["id"]
        and nightly.get("selection_source") == "baseline"
        and nightly.get("parameters") == {}
        and _positive(nightly.get("measurement_seconds"))
        and nightly.get("series_key") == search["series_key"]
        and config.get("workload", {}).get("id") == settings.workload_id
        and config.get("workload", {}).get("coding_checks") == search.get("coding_checks")
        and run["sample_size"] == settings.samples
        and config.get("serving") == current
        and eligible(run, run)
    )


def round_baseline_id(report):
    """Resolve the measured reference for new rounds and historical reports."""
    for row in report:
        if row.get("configuration") == 1 and row.get("status") == "success":
            return row.get("benchmark_id")
        if row.get("kind") in {"trial", "confirmation"} and row.get("baseline_id"):
            return row["baseline_id"]
    return None


def _positive(value):
    return type(value) in (int, float) and math.isfinite(value) and value > 0


def complete(run):
    """Require one successful completion for each expected request."""
    count = run["sample_size"]
    return (
        type(count) is int
        and count > 0
        and run["metrics"].get("request_totals") == {"total": count, "successful": count, "errored": 0, "incomplete": 0}
    )


def rate(run):
    value = run["metrics"].get("aggregate_output_tokens_per_second")
    return value if complete(run) and _positive(value) else None


def _latency(run, percentile):
    metrics = run["metrics"]
    for key, scale in (("request_latency_ms", 1), ("request_latency", 1000)):
        value = metrics.get(key)
        for field in ("successful", "percentiles", percentile):
            if not isinstance(value, dict):
                value = None
                break
            value = value.get(field)
        if value is not None:
            return value * scale if _positive(value) and _positive(value * scale) else None
    return None


def median_latency(run):
    """Return median end-to-end request latency in milliseconds."""
    return _latency(run, "p50")


def p95_latency(run):
    """Return the successful-request p95 in milliseconds."""
    return _latency(run, "p95")


def latency_issues(candidate, baseline):
    issues = []
    before, after = median_latency(baseline), median_latency(candidate)
    base_tail, trial_tail = p95_latency(baseline), p95_latency(candidate)
    if before is None or after is None:
        issues.append("Comparable median request latency is missing")
    elif candidate["id"] != baseline["id"] and after >= before:
        issues.append("Median request latency did not improve")
    if base_tail is None or trial_tail is None:
        issues.append("Comparable p95 request latency is missing")
    elif (before is not None and before > base_tail) or (after is not None and after > trial_tail):
        issues.append("Request latency percentiles are inconsistent")
    elif trial_tail > base_tail:
        issues.append(_p95_increase(base_tail, trial_tail))
    return issues


def comparison_diagnostics(candidate, baseline, *, include_length_changes=False, legacy=False):
    """Return blocking issues and independent length warnings for the recorded policy."""
    issues = []
    lengths = 0
    length_changes = []
    if not complete(candidate) or not complete(baseline):
        issues.append("A complete successful request measurement is missing")
    elif legacy and (rate(candidate) is None or rate(baseline) is None):
        issues.append("A complete successful throughput measurement is missing")
    candidate_config, base_config = candidate["configuration"], baseline["configuration"]
    candidate_nightly, base_nightly = candidate_config.get("nightly") or {}, base_config.get("nightly") or {}
    if not legacy and (
        candidate_nightly.get("selection_policy") != SELECTION_POLICY
        or base_nightly.get("selection_policy") != SELECTION_POLICY
    ):
        issues.append("The measurements do not share the current selection policy")
    if not legacy and candidate_nightly.get("baseline_id", baseline["id"]) != baseline["id"]:
        issues.append("The trial refers to a different baseline")
    series = candidate_nightly.get("series_key")
    if not series or series != base_nightly.get("series_key"):
        issues.append("Measurement environments differ")
    workload_id = candidate_config.get("workload", {}).get("id")
    same_workload = bool(workload_id) and workload_id == base_config.get("workload", {}).get("id")
    if not same_workload:
        issues.append("Request datasets differ")
    base_rows = baseline["metrics"].get("replay_samples") or []
    samples = candidate["metrics"].get("replay_samples") or []
    by_source = _samples_by_source(samples)
    base_ids = _samples_by_source(base_rows)
    if (
        candidate["sample_size"] != baseline["sample_size"]
        or not by_source
        or not base_ids
        or len(base_rows) != baseline["sample_size"]
        or len(by_source) != len(base_rows)
        or len(samples) != len(base_rows)
        or base_ids.keys() != by_source.keys()
        or any(not _is_token_count(row.get("output_tokens")) for rows in (base_rows, samples) for row in rows)
    ):
        issues.append("Per-request comparison data is missing or the request sets differ")
    else:
        if not legacy:
            issues.extend(coding_quality_issues(candidate, baseline, by_source, base_ids))
        finishes, native, empty_text = 0, 0, 0
        terminal_reasons = {"stop", "tool_calls"} if legacy else {"stop", "tool_calls", "function_call"}
        for request_number, original in enumerate(base_rows, start=1):
            row = by_source[original["source_log_id"]]
            baseline_tokens, trial_tokens = original["output_tokens"], row["output_tokens"]
            reason = row.get("finish_reason")
            budget = row.get("fixed_output_budget")
            reached_fixed_budget = (
                reason == "length"
                and type(budget) is int
                and budget > 0
                and budget == original.get("fixed_output_budget") == trial_tokens == baseline_tokens
            )
            if reason != original.get("finish_reason") or (reason not in terminal_reasons and not reached_fixed_budget):
                finishes += 1
            if row.get("native_finish_reason") != original.get("native_finish_reason"):
                native += 1
            if not legacy and reason == "stop" and baseline_tokens > 0 and trial_tokens == 0:
                empty_text += 1
            if not (4 * baseline_tokens <= 5 * trial_tokens <= 6 * baseline_tokens):
                lengths += 1
                if include_length_changes and same_workload and workload_id:
                    length_changes.append(
                        {
                            "request_number": request_number,
                            "baseline_tokens": baseline_tokens,
                            "trial_tokens": trial_tokens,
                            "change_percent": (
                                100 * (trial_tokens - baseline_tokens) / baseline_tokens if baseline_tokens else None
                            ),
                        }
                    )
        if finishes:
            issues.append(f"{finishes} answers have a different or incomplete finish reason")
        if native:
            issues.append(f"{native} answers have a different native finish reason")
        if empty_text:
            noun = "response" if empty_text == 1 else "responses"
            issues.append(f"{empty_text} text {noun} returned no output where the baseline returned tokens")
        if legacy and lengths:
            issues.append(f"{lengths} answer lengths differ by more than 20% from baseline")

    if legacy:
        before, after = p95_latency(baseline), p95_latency(candidate)
        if before is None or after is None:
            issues.append("Comparable p95 request latency is missing")
        elif after > before * 1.1:
            issues.append(f"p95 latency increased by {(after / before - 1) * 100:.1f}% (maximum 10%)")
    else:
        issues.extend(latency_issues(candidate, baseline))
    return issues, lengths if same_workload else 0, length_changes


def borderline_p95(candidate, baseline):
    """The 5% band admits diagnostic repeats only. Ordinary eligibility still rejects every p95 increase."""
    before, after = p95_latency(baseline), p95_latency(candidate)
    if before is None or after is None or not before < after <= 1.05 * before:
        return False
    return eligibility_issues(candidate, baseline) == [_p95_increase(before, after)]


def _p95_increase(before, after):
    return f"p95 request latency increased from {before:g} to {after:g} ms"


def trial_eligible(candidate, baseline, *, frozen_workload):
    """Compare a completed trial to a baseline, including replay checks where available."""
    if frozen_workload:
        return eligible(candidate, baseline)
    return (
        complete(candidate)
        and complete(baseline)
        and candidate["sample_size"] == baseline["sample_size"]
        and not latency_issues(candidate, baseline)
    )


def _is_token_count(value):
    return (type(value) is int or (type(value) is float and value.is_integer())) and value >= 0


def _samples_by_source(rows):
    samples = {}
    if not isinstance(rows, list):
        return samples
    for row in rows:
        source_id = row.get("source_log_id") if isinstance(row, dict) else None
        if type(source_id) is not int and not (isinstance(source_id, str) and source_id.strip()):
            return {}
        samples[source_id] = row
    return samples


def eligibility_issues(candidate, baseline):
    """Explain the response, workload and latency checks used for automatic adoption."""
    issues, _, _ = comparison_diagnostics(candidate, baseline)
    return issues


def eligible(candidate, baseline):
    """Require matched tasks, complete answers, lower median latency and no tail regression."""
    return not eligibility_issues(candidate, baseline)


def select_state(search, runs, report):
    """Persist an observed winner, not production adoption or a statistical claim."""
    state = copy.deepcopy(search["state"])
    by_id = {run["id"]: run for run in runs}
    baseline_id = round_baseline_id(report)
    baseline = by_id.get(baseline_id)
    if baseline is None or not eligible(baseline, baseline):
        return state
    state["reference_id"] = search["reference_id"] or baseline_id
    valid = [baseline] + [run for run in runs if run["id"] != baseline_id and eligible(run, baseline)]
    winner = min(valid, key=lambda run: (median_latency(run), run["id"]))
    previous_latency = state.get("best_median_latency_ms")
    if not _positive(previous_latency) or median_latency(winner) < previous_latency:
        state["best_benchmark_id"] = winner["id"]
        state["best_parameters"] = winner["configuration"]["nightly"]["parameters"]
        state["best_median_latency_ms"] = median_latency(winner)
        state["best_throughput"] = rate(winner)
    if "adaptive_baseline" in search:
        state["adaptive_baseline"] = search["adaptive_baseline"]
        attempted = {canonical(params): params for params in search["attempted"]}
        for outcome in report:
            if outcome.get("kind") == "trial" and outcome.get("status") in {"success", "failed", "stalled"}:
                params = outcome["parameters"]
                attempted[canonical(params)] = params
        state["attempted_parameters"] = list(attempted.values())[-128:]
        state["refinements"] = {
            key: value
            for key, value in search.get("refinements", {}).items()
            if canonical({key: value}) not in attempted
        }
    state["iterations"] = state.get("iterations", 0) + 1
    state["guardrails"] = {"output_token_warning_ratio": [0.8, 1.2], "max_p95_latency_ratio": 1.0}
    return state


def adoption_candidate(search, runs, report):
    """Select only a measured improvement over this round's production baseline."""
    baseline_id = round_baseline_id(report)
    baseline = next((run for run in runs if run["id"] == baseline_id), None)
    if baseline is None or not eligible(baseline, baseline):
        return None
    config = baseline["configuration"]
    if (
        config.get("nightly", {}).get("selection_policy") != SELECTION_POLICY
        or config.get("nightly", {}).get("series_key") != search["series_key"]
        or config.get("workload", {}).get("id") != search["workload_id"]
    ):
        return None
    by_id = {run["id"]: run for run in runs}
    trials = {
        row["benchmark_id"]
        for row in report
        if row.get("kind") == "trial" and row.get("status") == "success" and row["benchmark_id"] != baseline_id
    }

    def qualifies(run):
        return (
            run is not None
            and (run["configuration"].get("nightly") or {}).get("baseline_id") == baseline_id
            and eligible(run, baseline)
        )

    candidates = []
    for row in report:
        if row.get("kind") != "confirmation" or row.get("status") != "success":
            continue
        original_id, confirmation_id = row.get("confirms_benchmark_id"), row.get("benchmark_id")
        if original_id not in trials or confirmation_id in trials or confirmation_id == baseline_id:
            continue
        trial, confirmation = by_id.get(original_id), by_id.get(confirmation_id)
        if not qualifies(trial) or not qualifies(confirmation):
            continue
        parameters = confirmation["configuration"]["nightly"].get("parameters") or {}
        if parameters != trial["configuration"]["nightly"].get("parameters"):
            continue
        if not parameters or parameters.keys() - VARIED_KEYS:
            continue
        if any(type(parameters[key]) is not int or parameters[key] <= 0 for key in BATCHING_KEYS & parameters.keys()):
            continue
        if parameters.get("kv_cache_dtype", "auto") not in {"auto", "fp8"}:
            continue
        if type(parameters.get("enable_prefix_caching", False)) is not bool:
            continue
        try:
            overrides = ServingOverrides(**parameters)
        except ValueError:
            continue
        candidates.append(
            (max(median_latency(trial), median_latency(confirmation)), confirmation["id"], original_id, overrides)
        )
    if not candidates:
        return None
    _, confirmation_id, trial_id, overrides = min(candidates, key=lambda item: (item[0], item[1]))
    return {
        "benchmark_id": confirmation_id,
        "confirmation_benchmark_id": confirmation_id,
        "trial_benchmark_id": trial_id,
        "baseline_id": baseline_id,
        "workload_id": search["workload_id"],
        "parameters": overrides.model_dump(exclude_none=True),
        "selection_policy": SELECTION_POLICY,
        "median_latency_ms": median_latency(by_id[confirmation_id]),
        "baseline_median_latency_ms": median_latency(baseline),
        "p95_latency_ms": p95_latency(by_id[confirmation_id]),
        "baseline_p95_latency_ms": p95_latency(baseline),
        "throughput": rate(by_id[confirmation_id]),
        "baseline_throughput": rate(baseline),
    }
