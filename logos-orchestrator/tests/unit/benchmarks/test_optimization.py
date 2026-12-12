import copy

import pytest

from logos.benchmarks import optimization as optimizer
from logos.benchmarks.configuration import NGRAM_CONFIG, QWEN_MTP_CONFIG


def measured(identifier, throughput, *, median=500, sequences=16, baseline_id=None):
    return {
        "id": identifier,
        "sample_size": 1,
        "configuration": {
            "workload": {"id": "a" * 64},
            "nightly": {
                "selection_policy": optimizer.SELECTION_POLICY,
                "series_key": "series",
                "parameters": {"max_num_seqs": sequences},
                **({"baseline_id": baseline_id} if baseline_id is not None else {}),
            },
        },
        "metrics": {
            "aggregate_output_tokens_per_second": throughput,
            "request_totals": {"total": 1, "successful": 1, "errored": 0, "incomplete": 0},
            "request_latency_ms": {"successful": {"percentiles": {"p50": median, "p95": 1000}}},
            "replay_samples": [{"source_log_id": 8, "output_tokens": 100, "finish_reason": "stop"}],
        },
    }


def test_search_reuses_winner_keeps_reference_and_resets_changed_conditions():
    current = {"max_num_seqs": 16, "max_num_batched_tokens": 4096, "dtype": "float16"}
    snapshot = {"runtime": {"devices": {"devices": [{"uuid": "gpu1", "used_memory_mb": 123}]}}}
    workload = {"id": "a" * 64, "name": "Trial", "request_count": 10, "provenance": "synthetic"}
    search = optimizer.context(current, snapshot, workload, {})
    search["state"].update(reference_id=1, best_parameters={"max_num_seqs": 32, "max_num_batched_tokens": 8192})
    next_search = optimizer.context(current, snapshot, workload, search["state"])
    assert next_search["state"]["best_parameters"] == {"max_num_seqs": 32, "max_num_batched_tokens": 8192}
    snapshot["runtime"]["devices"]["devices"][0]["used_memory_mb"] = 999
    assert optimizer.context(current, snapshot, workload, search["state"])["reference_id"] == 1
    snapshot["runtime"]["devices"]["devices"][0]["uuid"] = "gpu2"
    assert optimizer.context(current, snapshot, workload, search["state"])["reference_id"] is None
    assert (
        optimizer.context({**current, "dtype": "bfloat16"}, snapshot, workload, search["state"])["reference_id"] is None
    )


@pytest.mark.parametrize(
    ("captured", "resolved"),
    [
        ({}, {"kv_cache_dtype": "auto", "speculative_config": ""}),
        ({"kv_cache_dtype": ""}, {"kv_cache_dtype": "auto", "speculative_config": ""}),
        ({"kv_cache_dtype": "fp8_e4m3"}, {"kv_cache_dtype": "fp8", "speculative_config": ""}),
    ],
)
def test_series_identity_uses_effective_cache_dtype_and_disabled_mtp(captured, resolved):
    workload = {"id": "a" * 64, "name": "Trial", "request_count": 10, "provenance": "synthetic"}
    snapshot = {}
    original = captured.copy()
    recorded = optimizer.context(captured, snapshot, workload, {})
    planned = optimizer.context(resolved, snapshot, workload, recorded["state"])

    assert recorded["series_key"] == planned["series_key"]
    assert recorded["state"]["environment_key"] == planned["state"]["environment_key"]
    assert captured == original
    assert (
        optimizer.context({**captured, "kv_cache_dtype": "fp8_e5m2"}, snapshot, workload, {})["series_key"]
        != recorded["series_key"]
    )
    assert (
        optimizer.context({**captured, "speculative_config": QWEN_MTP_CONFIG}, snapshot, workload, {})["series_key"]
        != recorded["series_key"]
    )


@pytest.mark.parametrize("failure", ["length", "native_reason", "latency", "incomplete", "workload", "hardware"])
def test_faster_runs_fail_selection_when_controls_do_not_match(failure):
    baseline, candidate = measured(1, 40), measured(2, 80, median=450)
    sample = candidate["metrics"]["replay_samples"][0]
    if failure == "length":
        sample["finish_reason"] = "length"
    if failure == "native_reason":
        baseline["metrics"]["replay_samples"][0]["native_finish_reason"] = "end_turn"
        sample["native_finish_reason"] = "stop_sequence"
    if failure == "latency":
        candidate["metrics"]["request_latency_ms"]["successful"]["percentiles"]["p95"] = 1200
    if failure == "incomplete":
        candidate["metrics"]["request_totals"]["incomplete"] = 1
    if failure == "workload":
        candidate["configuration"]["workload"]["id"] = "other"
    if failure == "hardware":
        candidate["configuration"]["nightly"]["series_key"] = "other"
    assert not optimizer.eligible(candidate, baseline)


@pytest.mark.parametrize("candidate_budget", [None, 90, 100])
def test_only_matching_fixed_output_budgets_are_eligible(candidate_budget):
    baseline, candidate = measured(1, 40), measured(2, 80, median=450)
    baseline["metrics"]["replay_samples"][0].update(finish_reason="length", fixed_output_budget=100)
    candidate["metrics"]["replay_samples"][0].update(finish_reason="length", fixed_output_budget=candidate_budget)
    assert optimizer.eligible(candidate, baseline) is (candidate_budget == 100)


def test_baseline_at_its_output_limit_requires_the_trial_to_end_the_same_way():
    baseline, candidate = measured(1, 40), measured(2, 80, median=450)
    baseline["metrics"]["replay_samples"][0].update(finish_reason="length", fixed_output_budget=100)
    assert optimizer.eligible(baseline, baseline)
    assert not optimizer.eligible(candidate, baseline)  # Trial ended with stop at the same token count.


def test_current_policy_accepts_matching_terminal_function_calls():
    baseline, candidate = measured(1, 80), measured(2, 60, median=450)
    for run in (baseline, candidate):
        run["metrics"]["replay_samples"][0]["finish_reason"] = "function_call"
    assert optimizer.eligible(candidate, baseline)
    assert optimizer.comparison_diagnostics(candidate, baseline, legacy=True)[0] == [
        "1 answers have a different or incomplete finish reason"
    ]
    candidate["metrics"]["replay_samples"][0]["finish_reason"] = "tool_calls"
    assert not optimizer.eligible(candidate, baseline)


@pytest.mark.parametrize(
    ("reason", "baseline_tokens", "blocked"),
    [("stop", 100, True), ("stop", 0, False), ("tool_calls", 100, False), ("function_call", 100, False)],
)
def test_empty_text_response_is_blocked_only_for_previous_nonempty_output(reason, baseline_tokens, blocked):
    baseline, candidate = measured(1, 80), measured(2, 60, median=450)
    baseline["metrics"]["replay_samples"][0].update(output_tokens=baseline_tokens, finish_reason=reason)
    candidate["metrics"]["replay_samples"][0].update(output_tokens=0, finish_reason=reason)
    issues, warnings, _ = optimizer.comparison_diagnostics(candidate, baseline)
    assert issues == (["1 text response returned no output where the baseline returned tokens"] if blocked else [])
    assert warnings == (1 if baseline_tokens else 0)


def test_selection_retains_fixed_reference_and_measured_incumbent():
    search = {"state": {"iterations": 2}, "reference_id": 7}
    baseline, incumbent, slower = (
        measured(10, 40),
        measured(11, 35, median=350, sequences=32),
        measured(12, 80, median=420, sequences=64),
    )
    state = optimizer.select_state(
        search, [baseline, incumbent, slower], [{"configuration": 1, "status": "success", "benchmark_id": 10}]
    )
    assert state["reference_id"] == 7
    assert state["best_parameters"] == {"max_num_seqs": 32}
    assert state["iterations"] == 3
    lower = optimizer.select_state(
        {"state": state, "reference_id": 7},
        [measured(20, 30), measured(21, 90, median=400, sequences=64)],
        [{"configuration": 1, "status": "success", "benchmark_id": 20}],
    )
    assert lower["best_benchmark_id"] == 11
    assert lower["best_parameters"] == {"max_num_seqs": 32}
    assert lower["best_throughput"] == 35
    assert lower["best_median_latency_ms"] == 350
    assert lower["iterations"] == 4
    previous = copy.deepcopy(state)
    assert optimizer.select_state({"state": state, "reference_id": 7}, [], []) == previous


def test_changed_daily_cohort_retains_candidate_parameters_without_comparing_old_rates():
    current = {"max_num_seqs": 16, "max_num_batched_tokens": 4096}
    workload = {
        "id": "a" * 64,
        "name": "Recent requests",
        "request_count": 50,
        "provenance": "production",
        "source_selection": {"username": "source.user", "user_id": 1},
    }
    first = optimizer.context(current, {}, workload, {})
    previous = {**first["state"], "best_parameters": {"max_num_seqs": 32}, "best_throughput": 99, "reference_id": 7}
    next_night = optimizer.context(current, {}, {**workload, "id": "b" * 64}, previous)
    assert next_night["state"]["best_parameters"] == {"max_num_seqs": 32}
    assert "best_throughput" not in next_night["state"]
    assert next_night["reference_id"] is None
    assert optimizer.context(current, {}, workload, previous)["state"]["best_throughput"] == 99
    different_user = {**workload, "source_selection": {"username": "another.user", "user_id": 2}}
    assert "best_parameters" not in optimizer.context(current, {}, different_user, previous)["state"]


def test_policy_upgrade_keeps_actual_adoption_and_resets_old_search_results():
    workload = {"id": "a" * 64, "name": "Trial", "request_count": 1, "provenance": "synthetic"}
    legacy = optimizer.context({}, {}, workload, {})["state"]
    legacy.pop("selection_policy")
    legacy.update(
        best_parameters={"max_num_seqs": 128},
        best_throughput=980,
        reference_id=7,
        production_adoption={"benchmark_id": 5},
        attempted_parameters=[{"max_num_seqs": 32}],
    )
    state = optimizer.context({}, {}, workload, legacy)["state"]
    assert state["selection_policy"] == optimizer.SELECTION_POLICY
    assert state["production_adoption"] == {"benchmark_id": 5}
    assert {"reference_id", "best_parameters", "best_throughput", "attempted_parameters"}.isdisjoint(state)


def test_search_records_only_attempted_trials_in_the_round():
    baseline = measured(10, 40)
    search = {
        "state": {},
        "reference_id": None,
        "adaptive_baseline": {"max_num_seqs": 16},
        "attempted": [{}, {"max_num_seqs": 8}],
        "refinements": {"max_num_seqs": 24, "max_num_batched_tokens": 1536},
    }
    report = [
        {"configuration": 1, "status": "success", "benchmark_id": 10, "kind": "baseline"},
        {"configuration": 2, "status": "stalled", "kind": "trial", "parameters": {"max_num_seqs": 24}},
        {"configuration": 3, "status": "window_closed", "kind": "trial", "parameters": {"max_num_seqs": 12}},
    ]
    state = optimizer.select_state(search, [baseline], report)
    assert state["attempted_parameters"] == [{}, {"max_num_seqs": 8}, {"max_num_seqs": 24}]
    assert state["adaptive_baseline"] == {"max_num_seqs": 16}
    assert state["refinements"] == {"max_num_batched_tokens": 1536}


def adoption_report():
    return [
        {"configuration": 1, "status": "success", "benchmark_id": 10, "kind": "baseline"},
        {"configuration": 2, "status": "success", "benchmark_id": 11, "kind": "trial"},
        {
            "configuration": 3,
            "status": "success",
            "benchmark_id": 12,
            "kind": "confirmation",
            "confirms_benchmark_id": 11,
        },
    ]


@pytest.mark.parametrize("parameters", [{"enable_prefix_caching": False}, {"speculative_config": NGRAM_CONFIG}])
def test_adoption_preserves_each_categorical_override(parameters):
    baseline, candidate, confirmation = (
        measured(10, 40),
        measured(11, 35, median=450, baseline_id=10),
        measured(12, 37, median=460, baseline_id=10),
    )
    for run in (candidate, confirmation):
        run["configuration"]["nightly"]["parameters"] = parameters
    search = {"series_key": "series", "workload_id": "a" * 64}
    adoption = optimizer.adoption_candidate(search, [baseline, candidate, confirmation], adoption_report())
    assert adoption["parameters"] == parameters


@pytest.mark.parametrize("median", [499, 500, 501])
def test_adoption_requires_a_fresh_strict_improvement_not_a_historical_record(median):
    baseline, candidate = measured(10, 40), measured(11, 35, median=350, sequences=32, baseline_id=10)
    confirmation = measured(12, 38, median=median, sequences=32, baseline_id=10)
    search = {"series_key": "series", "workload_id": "a" * 64, "state": {"best_throughput": 100}}
    report = adoption_report()
    adoption = optimizer.adoption_candidate(search, [baseline, candidate, confirmation], report)
    if median >= 500:
        assert adoption is None
    else:
        assert adoption["benchmark_id"] == 12
        assert adoption["trial_benchmark_id"] == 11
        assert adoption["baseline_id"] == 10
        assert adoption["parameters"] == {"max_num_seqs": 32}


@pytest.mark.parametrize(
    "failure",
    [
        "failed",
        "missing_median",
        "baseline",
        "series",
        "dataset",
        "unrelated_parameter",
        "mismatched_confirmation",
        "missing_confirmation",
        "unsafe_confirmation",
        "unlinked_trial",
        "another_baseline",
        "legacy_policy",
    ],
)
def test_adoption_rejects_unverified_or_unrelated_measurements(failure):
    baseline, candidate = measured(10, 40), measured(11, 80, median=425, sequences=32, baseline_id=10)
    confirmation = measured(12, 70, median=450, sequences=32, baseline_id=10)
    search = {"series_key": "series", "workload_id": "a" * 64}
    report = adoption_report()
    if failure == "failed":
        report[1]["status"] = "failed"
    if failure == "baseline":
        report[0]["status"] = "failed"
    if failure == "missing_median":
        del candidate["metrics"]["request_latency_ms"]["successful"]["percentiles"]["p50"]
    if failure == "series":
        search["series_key"] = "changed"
    if failure == "dataset":
        search["workload_id"] = "changed"
    if failure == "unrelated_parameter":
        for run in (candidate, confirmation):
            run["configuration"]["nightly"]["parameters"]["dtype"] = "auto"
    if failure == "mismatched_confirmation":
        confirmation["configuration"]["nightly"]["parameters"]["max_num_seqs"] = 16
    if failure == "missing_confirmation":
        report.pop()
    if failure == "unsafe_confirmation":
        confirmation["metrics"]["request_latency_ms"]["successful"]["percentiles"]["p95"] = 1001
    if failure == "unlinked_trial":
        candidate["configuration"]["nightly"].pop("baseline_id")
    if failure == "another_baseline":
        confirmation["configuration"]["nightly"]["baseline_id"] = 8
    if failure == "legacy_policy":
        candidate["configuration"]["nightly"].pop("selection_policy")
    assert optimizer.adoption_candidate(search, [baseline, candidate, confirmation], report) is None


def test_selection_explains_multiple_failures_without_disclosing_request_content():
    baseline, candidate = measured(1, 40), measured(2, 80, median=450)
    candidate["metrics"]["replay_samples"][0]["output_tokens"] = 30
    candidate["metrics"]["request_latency_ms"]["successful"]["percentiles"]["p95"] = 1200
    assert optimizer.eligibility_issues(candidate, baseline) == [
        "p95 request latency increased from 1000 to 1200 ms",
    ]
    assert not optimizer.eligible(candidate, baseline)


def test_length_changes_are_warnings_and_missing_throughput_does_not_block_latency_improvements():
    baseline = measured(10, None)
    trial = measured(11, None, median=450, sequences=32, baseline_id=10)
    confirmation = measured(12, 35, median=499, sequences=32, baseline_id=10)
    trial["metrics"]["replay_samples"][0]["output_tokens"] = 50
    issues, count, changes = optimizer.comparison_diagnostics(trial, baseline, include_length_changes=True)
    assert issues == [] and count == 1
    assert changes == [{"request_number": 1, "baseline_tokens": 100, "trial_tokens": 50, "change_percent": -50}]
    adoption = optimizer.adoption_candidate(
        {"series_key": "series", "workload_id": "a" * 64}, [baseline, trial, confirmation], adoption_report()
    )
    assert adoption["median_latency_ms"] == 499
    assert adoption["baseline_median_latency_ms"] == 500
    assert adoption["p95_latency_ms"] == adoption["baseline_p95_latency_ms"] == 1000
    assert adoption["baseline_throughput"] is None


@pytest.mark.parametrize("invalid", [None, 0, False, float("nan"), float("inf"), -2, "500"])
def test_missing_or_invalid_latency_blocks_adoption_for_replay_and_native_runs(invalid):
    baseline, candidate = measured(1, 40), measured(2, 80, median=invalid)
    assert not optimizer.trial_eligible(candidate, baseline, frozen_workload=False)
    assert not optimizer.trial_eligible(candidate, baseline, frozen_workload=True)


def test_native_guidellm_seconds_and_millisecond_snapshots_use_the_same_latency_units():
    baseline, candidate = measured(1, 80), measured(2, 40)
    candidate["metrics"].pop("request_latency_ms")
    candidate["metrics"]["request_latency"] = {"successful": {"percentiles": {"p50": 0.48, "p95": 1.0}}}
    assert optimizer.median_latency(candidate) == 480
    assert optimizer.trial_eligible(candidate, baseline, frozen_workload=False)
    candidate["metrics"]["request_latency"]["successful"]["percentiles"]["p95"] = 1.001
    assert not optimizer.trial_eligible(candidate, baseline, frozen_workload=False)


@pytest.mark.parametrize("source_id", [None, "", "   ", False, {}])
def test_invalid_replay_id_cannot_identify_a_matched_request(source_id):
    baseline, candidate = measured(1, 40), measured(2, 45, median=350)
    for run in (baseline, candidate):
        run["metrics"]["replay_samples"][0]["source_log_id"] = source_id
    assert not optimizer.eligible(candidate, baseline)


@pytest.mark.parametrize(
    ("p95", "median", "reason", "borderline"),
    [
        (1000, 400, "stop", False),
        (1001, 400, "stop", True),
        (1050, 400, "stop", True),
        (1050.1, 400, "stop", False),
        (1020, 500, "stop", False),
        (1020, 400, "length", False),
    ],
)
def test_borderline_tail_requires_a_faster_median_and_all_other_checks(p95, median, reason, borderline):
    baseline, candidate = measured(1, 40), measured(2, 45, median=median)
    candidate["metrics"]["request_latency_ms"]["successful"]["percentiles"]["p95"] = p95
    candidate["metrics"]["replay_samples"][0]["finish_reason"] = reason
    assert optimizer.borderline_p95(candidate, baseline) is borderline
    assert optimizer.eligible(candidate, baseline) is (p95 == 1000)
