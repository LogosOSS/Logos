from datetime import date

import pytest

from logos.benchmarks import completion, optimization
from logos.benchmarks.nightly import baseline_settings

WORKLOAD = {"id": "a" * 64, "request_count": 1}


def reference_context():
    schedule = {"last_run_date": date(2026, 11, 1), "last_run_window_revision": 5, "window_revision": 5}
    config = {"gpu_devices": "0", "vllm_config": {"max_num_seqs": 16, "extra_args": ["--enforce-eager"]}}
    recovery = {"provider_id": 11, "model": "example", "lane_id": "serving", "lane_config": config}
    lane = {"nightly_engine_fingerprint": "c" * 64, "nightly_vllm_version": "0.26.0", "occupied_gpu_devices": "0"}
    device = {"device_id": "gpu-a", "kind": "nvidia", "name": "Synthetic GPU", "memory_total_mb": 8192}
    snapshot = {"runtime": {"version_checksum": "v1", "devices": {"telemetry_available": True, "devices": [device]}}}
    return schedule, {"series_key": "test-series"}, baseline_settings({}, WORKLOAD), recovery, snapshot, lane


@pytest.mark.parametrize(
    "change",
    [
        "date",
        "window_revision",
        "workload",
        "profile",
        "batching",
        "extra_args",
        "provider",
        "model",
        "device",
        "placement",
        "worker_version",
        "engine",
    ],
)
def test_reference_scope_changes(change):
    context = reference_context()
    before = optimization.baseline_key(*context)
    assert before
    schedule, search, settings, recovery, snapshot, lane = context
    if change == "date":
        schedule["last_run_date"] = date(2026, 11, 2)
    elif change == "window_revision":
        schedule.update(window_revision=6, last_run_window_revision=6)
    elif change == "workload":
        settings.workload_id = "b" * 64
    elif change == "profile":
        settings.concurrency = 2
    elif change == "batching":
        recovery["lane_config"]["vllm_config"]["max_num_seqs"] = 32
    elif change == "extra_args":
        recovery["lane_config"]["vllm_config"]["extra_args"] = []
    elif change == "provider":
        recovery["provider_id"] = 12
    elif change == "model":
        recovery["model"] = "other"
    elif change == "device":
        snapshot["runtime"]["devices"]["devices"][0]["device_id"] = "gpu-b"
    elif change == "placement":
        lane["occupied_gpu_devices"] = "1"
    elif change == "worker_version":
        snapshot["runtime"]["version_checksum"] = "v2"
    else:
        lane["nightly_vllm_version"] = "0.27.0"
    assert optimization.baseline_key(*context) != before


def test_transient_usage_does_not_change_the_reference_but_missing_evidence_prevents_reuse():
    context = reference_context()
    before = optimization.baseline_key(*context)
    device = context[4]["runtime"]["devices"]["devices"][0]
    device.update(memory_used_mb=5678, temperature_celsius=79)
    assert optimization.baseline_key(*context) == before
    del device["device_id"]
    assert optimization.baseline_key(*context) is None


def measurement(identifier, median, baseline_id, parameters):
    return {
        "id": identifier,
        "sample_size": 1,
        "configuration": {
            "workload": {"id": WORKLOAD["id"]},
            "serving": {"max_num_seqs": 16},
            "nightly": {
                "baseline_key": "window-key",
                "baseline_id": baseline_id,
                "selection_policy": optimization.SELECTION_POLICY,
                "series_key": "test-series",
                "selection_source": "rule" if parameters else "baseline",
                "parameters": parameters,
                "measurement_seconds": 4,
            },
        },
        "metrics": {
            "request_totals": {"total": 1, "successful": 1, "errored": 0, "incomplete": 0},
            "request_latency_ms": {"successful": {"percentiles": {"p50": median, "p95": 60}}},
            "replay_samples": [{"source_log_id": 8, "output_tokens": 10, "finish_reason": "stop"}],
        },
    }


@pytest.mark.parametrize(
    "change",
    ["baseline_id", "series_key", "policy", "serving", "latency", "workload", "checks", "samples", "kind", "key"],
)
def test_reference_requires_the_actual_complete_matching_measurement(change):
    settings = baseline_settings({}, WORKLOAD)
    search = {"series_key": "test-series", "baseline_key": "window-key"}
    current = {"max_num_seqs": 16}
    run = measurement(80, 55, 80, {})
    assert optimization.reusable_baseline(run, search, settings, current)
    config = run["configuration"]
    if change == "baseline_id":
        config["nightly"]["baseline_id"] = 78
    elif change == "series_key":
        config["nightly"]["series_key"] = "other"
    elif change == "policy":
        del config["nightly"]["selection_policy"]
    elif change == "serving":
        config["serving"]["max_num_seqs"] = 8
    elif change == "latency":
        run["metrics"].pop("request_latency_ms")
    elif change == "workload":
        config["workload"]["id"] = "b" * 64
    elif change == "checks":
        search["coding_checks"] = {"1": "cursor-page-v1"}
    elif change == "samples":
        run["sample_size"] = 2
    elif change == "kind":
        config["nightly"]["selection_source"] = "confirmation"
    else:
        del config["nightly"]["baseline_key"]
    assert not optimization.reusable_baseline(run, search, settings, current)


def test_confirmation_selection_and_notification_resolve_a_reused_reference():
    parameters = {"max_num_seqs": 32}
    runs = [measurement(80, 55, 80, {}), measurement(93, 30, 80, parameters), measurement(94, 31, 80, parameters)]
    report = [
        {"kind": "trial", "benchmark_id": 93, "baseline_id": 80, "status": "success"},
        {
            "kind": "confirmation",
            "benchmark_id": 94,
            "baseline_id": 80,
            "confirms_benchmark_id": 93,
            "status": "success",
        },
    ]
    search = {"series_key": "test-series", "workload_id": WORKLOAD["id"], "state": {}, "reference_id": 80}
    assert optimization.select_state(search, runs, report)["best_benchmark_id"] == 93
    adoption = optimization.adoption_candidate(search, runs, report)
    assert adoption["baseline_id"] == 80
    assert adoption["confirmation_benchmark_id"] == 94
    report.append({**adoption, "status": "adopted"})
    notice = completion.result(runs, report)
    assert (notice["benchmark_id"], notice["baseline_id"], notice["baseline_median_latency_ms"]) == (94, 80, 55)
    assert sum(row["status"] == "success" for row in report) == 2
