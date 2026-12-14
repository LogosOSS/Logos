import pytest

from logos.benchmarks.completion import result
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


def test_completion_links_to_the_adopted_result_even_with_a_faster_rejected_measurement():
    report = [{"benchmark_id": i, "status": "success"} for i in (1, 2)]
    report.append({"benchmark_id": 1, "status": "adopted"})
    assert result([measurement(1, 40), measurement(2, 80)], report)["benchmark_id"] == 1


def test_completion_without_successful_measurements_has_no_invented_target():
    assert result([measurement(1, 40)], [{"benchmark_id": 1, "status": "failed"}]) == {}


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
    assert (captured["baseline_throughput"], captured["throughput"]) == (29.0, 29.5)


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
    assert captured["median_latency_ms"] == 35
    assert captured["baseline_median_latency_ms"] == 45
    assert captured["p95_latency_ms"] == captured["baseline_p95_latency_ms"] == 80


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
