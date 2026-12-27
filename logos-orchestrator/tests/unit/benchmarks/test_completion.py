import pytest

from logos.benchmarks.completion import description, notification_message, result
from logos.benchmarks.optimization import SELECTION_POLICY


def measurement(identifier, throughput):
    return {
        "id": identifier,
        "sample_size": 10,
        "configuration": {
            "workload": {"id": "frozen"},
            "nightly": {"baseline_id": 1, "original": {"max_num_seqs": 4}, "parameters": {"max_num_seqs": 5}},
        },
        "metrics": {
            "aggregate_output_tokens_per_second": throughput,
            "request_totals": {"total": 10, "successful": 10, "errored": 0, "incomplete": 0},
        },
    }


def test_completion_captures_a_concrete_current_result_and_its_changes():
    runs = [measurement(1, 27.1), measurement(2, 33.2), measurement(99, 100)]
    report = [{"benchmark_id": 1, "status": "success"}, {"benchmark_id": 2, "status": "success"}]
    captured = result(runs, report)
    assert captured["benchmark_id"] == 2
    assert captured["baseline_id"] == 1
    assert captured["changes"] == [{"parameter": "max_num_seqs", "before": 4, "after": 5}]
    assert "Benchmark #2" in description(captured)
    assert "max_num_seqs: 4 → 5" in description(captured)


def test_completion_links_to_the_adopted_result_even_with_a_faster_rejected_measurement():
    report = [{"benchmark_id": i, "status": "success"} for i in (1, 2)]
    report.append({"benchmark_id": 1, "status": "adopted"})
    assert result([measurement(1, 40), measurement(2, 80)], report)["benchmark_id"] == 1


def test_completion_without_successful_measurements_has_no_invented_target():
    assert result([measurement(1, 40)], [{"benchmark_id": 1, "status": "failed"}]) == {}
    assert description({}) == ""


def test_baseline_with_missing_latency_is_not_reported_as_the_result():
    baseline = measurement(1, 40)
    baseline["configuration"]["nightly"].update(series_key="series", selection_policy=SELECTION_POLICY)
    baseline["metrics"]["replay_samples"] = [
        {"source_log_id": i, "output_tokens": 10, "finish_reason": "stop"} for i in range(10)
    ]
    assert result([baseline], [{"benchmark_id": 1, "status": "success"}]) == {}


def test_completion_compares_throughput_with_this_rounds_baseline():
    report = [{"benchmark_id": i, "status": "success"} for i in (1, 2)]
    captured = result([measurement(1, 29.0), measurement(2, 29.5), measurement(99, 32.0)], report)
    assert captured["benchmark_id"] == 2
    assert "+1.7% vs. the same-round baseline of 29.0 tok/s" in description(captured)


def test_recovery_status_explains_interruption_and_successful_restoration():
    from logos.benchmarks.completion import status_description

    assert status_description("interrupted_recovered") == "Benchmark interrupted; worker configuration recovered"
    assert "requires attention" in status_description("recovery_required")


def test_latency_policy_reports_the_lower_median_and_never_ranks_by_token_rate():
    def timed(identifier, throughput, median, p95):
        run = measurement(identifier, throughput)
        run["sample_size"] = 1
        run["configuration"]["nightly"].update(series_key="series", selection_policy=SELECTION_POLICY)
        run["metrics"].update(
            request_totals={"total": 1, "successful": 1, "errored": 0, "incomplete": 0},
            request_latency_ms={"successful": {"percentiles": {"p50": median, "p95": p95}}},
            replay_samples=[{"source_log_id": 1, "output_tokens": 10, "finish_reason": "stop"}],
        )
        return run

    runs = [timed(1, 50, 45, 80), timed(2, 40, 35, 80), timed(3, 60, 30, 95)]
    report = [{"benchmark_id": run["id"], "status": "success"} for run in runs]
    captured = result(runs, report)
    assert captured["benchmark_id"] == 2
    assert "Median 45 → 35 ms, p95 80 → 80 ms" in description(captured)
    payload = {
        **captured,
        "status": "adoption_failed",
        "reason": "Lane unavailable",
        "parameters": {},
        "provider_name": "Worker",
    }
    assert "Median 45 → 35 ms" in notification_message(payload)[1]


def test_counts_unique_completed_trials_in_the_linked_results_round():
    report = [
        {"benchmark_id": 1, "kind": "baseline", "status": "success"},
        {"benchmark_id": 2, "kind": "trial", "status": "success"},
        {"benchmark_id": 2, "kind": "trial", "status": "success"},
        {"benchmark_id": 3, "kind": "trial", "status": "failed"},
        {"benchmark_id": 4, "kind": "trial", "status": "success"},
        {"benchmark_id": 5, "kind": "confirmation", "status": "success"},
        {"benchmark_id": 5, "status": "adopted"},
    ]
    runs = [measurement(i, i) for i in range(1, 6)]
    captured = result(runs, report)
    assert (captured["benchmark_id"], captured["measured_trial_count"]) == (5, 2)
    assert result(runs, report[:1])["measured_trial_count"] == 0


@pytest.mark.parametrize(
    "additional",
    [
        {"benchmark_id": 2, "status": "success"},
        {"benchmark_id": 99, "kind": "trial", "status": "success"},
        {"benchmark_id": 1, "kind": "trial", "status": "success"},
    ],
)
def test_omits_trial_count_for_partial_or_ambiguous_round_reports(additional):
    report = [{"benchmark_id": 1, "kind": "baseline", "status": "success"}, additional]
    assert "measured_trial_count" not in result([measurement(1, 40), measurement(2, 45)], report)


@pytest.mark.parametrize(
    ("count", "qualifications"),
    [
        ({"measured_trial_count": 0}, "No trial completed in this round."),
        ({"measured_trial_count": 1}, "The measured trial did not qualify in this round."),
        ({"measured_trial_count": 3}, "None of the 3 measured trials qualified in this round."),
        ({}, "No qualifying trial was recorded in this round."),
    ],
)
def test_describes_baseline_timings_once_and_scopes_the_trial_outcome(count, qualifications):
    payload = {
        "benchmark_id": 1,
        "baseline_id": 1,
        "selection_policy": SELECTION_POLICY,
        "median_latency_ms": 39867,
        "p95_latency_ms": 70802,
        "baseline_median_latency_ms": 39867,
        "baseline_p95_latency_ms": 70802,
        **count,
    }
    assert description(payload).strip() == "Round baseline #1. Median 39.9 s, p95 70.8 s. " + qualifications
    assert description({"benchmark_id": 2, "baseline_id": 1, "changes": []}).strip() == "Benchmark #2."
