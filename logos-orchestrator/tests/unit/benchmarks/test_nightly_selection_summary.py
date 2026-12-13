from contextlib import nullcontext
from unittest.mock import Mock

import pytest

from logos.benchmarks import nightly_store
from logos.benchmarks.optimization import SELECTION_POLICY


def measurement(identifier, workload, throughput, baseline_id=None):
    return {
        "model_provider_id": 31,
        "id": identifier,
        "sample_size": 1,
        "configuration": {
            "workload": {"id": workload},
            "nightly": {"baseline_id": baseline_id, "series_key": "same-worker"},
        },
        "metrics": {
            "aggregate_output_tokens_per_second": throughput,
            "request_totals": {"total": 1, "successful": 1, "errored": 0, "incomplete": 0},
            "replay_samples": [{"source_log_id": 10, "output_tokens": 100, "finish_reason": "stop"}],
            "request_latency_ms": {"successful": {"percentiles": {"p95": 1000}}},
        },
    }


@pytest.mark.parametrize("workload_id", [None, "current"])
def test_selection_summary_distinguishes_an_unverified_record_from_an_eligible_result(monkeypatch, workload_id):
    db = Mock()
    db.session.execute.return_value.mappings.return_value = [
        measurement(15, "current", None, baseline_id=10),
        measurement(14, "current", 55),
        measurement(13, "other", 100, baseline_id=13),
        measurement(11, "current", 47, baseline_id=10),
        measurement(10, "current", 40, baseline_id=10),
    ]
    monkeypatch.setattr(nightly_store, "DBManager", lambda: nullcontext(db))

    summary = nightly_store.selection_summary(31, workload_id)

    assert summary["best_observed"]["benchmark_id"] == 14
    assert summary["best_observed"]["issues"] == ["No comparison baseline was recorded"]
    assert summary["best_eligible"]["benchmark_id"] == 11
    assert [item["benchmark_id"] for item in summary["comparisons"]] == [15, 14, 11, 10]
    assert summary["comparisons"][0]["throughput"] is None


def test_selection_summary_has_no_winner_when_no_measurement_is_available(monkeypatch):
    db = Mock()
    db.session.execute.return_value.mappings.return_value = []
    monkeypatch.setattr(nightly_store, "DBManager", lambda: nullcontext(db))

    assert nightly_store.selection_summary(31) == {
        "best_observed": None,
        "best_eligible": None,
        "comparisons": [],
    }


def test_current_winners_follow_latency_and_keep_length_warnings_and_historical_results():
    legacy = measurement(9, "w", 900, baseline_id=9)
    baseline = measurement(10, "w", 80, baseline_id=10)
    faster = measurement(11, "w", None, baseline_id=10)
    bad_tail = measurement(12, "w", 110, baseline_id=10)
    for row, median, tail in ((baseline, 500, 1000), (faster, 420, 1000), (bad_tail, 380, 1001)):
        row["configuration"]["nightly"]["selection_policy"] = SELECTION_POLICY
        row["metrics"]["request_latency_ms"]["successful"]["percentiles"].update(p50=median, p95=tail)
    faster["metrics"]["replay_samples"][0]["output_tokens"] = 70
    summary = nightly_store._summarize([bad_tail, faster, baseline, legacy], "w", 11)
    assert summary["best_observed"]["benchmark_id"] == 12
    assert summary["best_observed"]["issues"] == ["p95 request latency increased from 1000 to 1001 ms"]
    winner = summary["best_eligible"]
    assert (winner["benchmark_id"], winner["throughput"], winner["issues"]) == (11, None, [])
    assert winner["length_mismatches"] == 1
    assert winner["length_changes"] == [
        {"request_number": 1, "baseline_tokens": 100, "trial_tokens": 70, "change_percent": -30}
    ]
    assert winner["median_latency_ms"] == 420 and winner["baseline_median_latency_ms"] == 500
    assert summary["comparisons"][-1]["issues"] == []


@pytest.mark.parametrize("old_issues", [[], ["2 answer lengths differ by more than 20% from baseline"]])
def test_historical_outcome_survives_its_baseline_leaving_the_recent_results(old_issues):
    past = measurement(150, "w", 55, baseline_id=10)
    past["configuration"]["nightly"].update(selection_issues=old_issues, eligible_for_selection=not old_issues)
    summary = nightly_store._summarize([past], "w", None)
    assert summary["best_observed"]["issues"] == old_issues
    assert bool(summary["best_eligible"]) is (not old_issues)


def test_several_pairs_are_summarized_from_one_query(monkeypatch):
    db = Mock()
    db.session.execute.return_value.mappings.return_value = [
        {**measurement(20, "w", 60, baseline_id=19), "model_provider_id": 32},
        {**measurement(19, "w", 50), "model_provider_id": 32},
        measurement(14, "current", 55),
    ]
    monkeypatch.setattr(nightly_store, "DBManager", lambda: nullcontext(db))

    summaries = nightly_store.selection_summaries([31, 32, 33])

    assert db.session.execute.call_count == 1
    assert summaries[31]["best_observed"]["benchmark_id"] == 14
    assert summaries[32]["best_observed"]["benchmark_id"] == 20
    assert summaries[33] == {"best_observed": None, "best_eligible": None, "comparisons": []}


def test_length_diagnostics_fetch_only_the_requested_run_and_use_baseline_order(monkeypatch):
    baseline = measurement(10, "current", 40, baseline_id=10)
    trial = measurement(11, "current", 55, baseline_id=10)
    other = measurement(12, "current", 56, baseline_id=10)
    for run, counts in (
        (baseline, [100, 100, 100, 100, 0]),
        (trial, [75.0, 141, 80, 120, 7]),
        (other, [55, 100, 100, 100, 0]),
    ):
        run["sample_size"] = 5
        run["metrics"]["request_totals"].update(total=5, successful=5)
        run["metrics"]["replay_samples"] = [
            {"source_log_id": 99 + index, "output_tokens": count, "finish_reason": "stop"}
            for index, count in enumerate(counts)
        ]
    trial["metrics"]["replay_samples"].reverse()
    db = Mock()
    db.session.execute.return_value.mappings.return_value = [other, trial, baseline]
    monkeypatch.setattr(nightly_store, "DBManager", lambda: nullcontext(db))

    summary = nightly_store.selection_summary(31)
    assert [row["length_mismatches"] for row in summary["comparisons"]] == [1, 3, 0]
    assert all("length_changes" not in row for row in summary["comparisons"])
    details = nightly_store.selection_summary(31, length_comparison_id=11)
    excluded = details["comparisons"][1]
    assert excluded["issues"] == ["3 answer lengths differ by more than 20% from baseline"]
    assert excluded["length_changes"] == [
        {"request_number": 1, "baseline_tokens": 100, "trial_tokens": 75, "change_percent": -25},
        {"request_number": 2, "baseline_tokens": 100, "trial_tokens": 141, "change_percent": 41},
        {"request_number": 5, "baseline_tokens": 0, "trial_tokens": 7, "change_percent": None},
    ]
    assert "length_changes" not in details["comparisons"][0]
    assert "source_log_id" not in str(details)


@pytest.mark.parametrize("legacy", ["missing samples", "different request set", "different workload"])
def test_mismatched_or_missing_replays_have_no_length_details(monkeypatch, legacy):
    baseline = measurement(10, "current", 40, baseline_id=10)
    trial = measurement(11, "current", 55, baseline_id=10)
    trial["metrics"]["replay_samples"][0]["output_tokens"] = 50
    if legacy == "missing samples":
        baseline["metrics"]["replay_samples"] = None
    elif legacy == "different request set":
        baseline["metrics"]["replay_samples"][0]["source_log_id"] = 99
    else:
        baseline["configuration"]["workload"]["id"] = "other"
    db = Mock()
    db.session.execute.return_value.mappings.return_value = [trial, baseline]
    monkeypatch.setattr(nightly_store, "DBManager", lambda: nullcontext(db))

    [comparison, *_] = nightly_store.selection_summary(31, length_comparison_id=11)["comparisons"]
    assert comparison["issues"]
    assert comparison["length_mismatches"] == 0
    assert comparison["length_changes"] == []
