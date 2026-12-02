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
