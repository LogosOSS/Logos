from datetime import datetime, timedelta, timezone
from unittest.mock import AsyncMock

import pytest

from logos.benchmarks.configuration import NGRAM_CONFIG
from logos.benchmarks.deployment import deployment_snapshot
from logos.benchmarks.guidellm_runner import extract_serving_configuration
from logos.logosnode_registry import (
    LogosNodeCommandError,
    LogosNodeOfflineError,
    LogosNodeRuntimeRegistry,
    ProviderSession,
)


def snapshot(lanes=None):
    return {
        "last_heartbeat": datetime.now(timezone.utc).isoformat(),
        "runtime": {
            "timestamp": (datetime.now(timezone.utc) - timedelta(seconds=2)).isoformat(),
            "lanes": (
                lanes
                if lanes is not None
                else [
                    {
                        "lane_id": "lane-a",
                        "model": "test-model",
                        "runtime_state": "running",
                        "lane_config": {"vllm_config": {"max_num_seqs": 4, "max_num_batched_tokens": 2048}},
                    }
                ]
            ),
        },
    }


def test_current_configuration_requires_online_unambiguous_worker_telemetry():
    live = snapshot()
    result = deployment_snapshot(live, "test-model", online=True, series_key="series")
    assert result["available"] and result["configuration"]["max_num_seqs"] == 4
    assert result["observed_at"] == live["runtime"]["timestamp"]
    assert result["observed_at"] != live["last_heartbeat"]
    for source, online in [
        (None, False),
        (live, False),
        (snapshot([]), True),
    ]:
        unavailable = deployment_snapshot(source, "test-model", online=online)
        assert not unavailable["available"] and unavailable["configuration"] == {}


def test_temporary_benchmark_configuration_is_marked_as_maintenance():
    result = deployment_snapshot(snapshot(), "test-model", online=True, maintenance=True)
    assert result["maintenance"]


@pytest.mark.parametrize(
    "runtime_state,sleep_state,available",
    [
        ("loaded", "awake", True),
        ("running", "awake", True),
        ("stopped", "awake", False),
        ("error", "awake", False),
        ("starting", "awake", False),
        ("loaded", "sleeping", False),
        (None, "awake", False),
    ],
)
def test_deployment_requires_a_ready_lane_even_when_the_worker_is_online(runtime_state, sleep_state, available):
    live = snapshot()
    live["runtime"]["lanes"][0].update(runtime_state=runtime_state, sleep_state=sleep_state)

    result = deployment_snapshot(live, "test-model", online=True)

    assert result["available"] is available
    assert result["lane_state"] == runtime_state
    assert result["configuration"] == ({"max_num_seqs": 4, "max_num_batched_tokens": 2048} if available else {})


def test_multi_replica_worker_uses_ready_settings_only():
    active = snapshot()["runtime"]["lanes"][0]
    idle = {**active, "runtime_state": "cold", "lane_config": {}}
    same = deployment_snapshot(snapshot([idle, active, active]), "test-model", online=True, series_key="series")
    assert same["status"] == "active" and same["active_replicas"] == 2
    assert same["configuration"]["max_num_seqs"] == 4
    mixed = deployment_snapshot(
        snapshot([active, {**active, "lane_id": "lane-b", "lane_config": {}}]), "test-model", online=True
    )
    assert mixed["available"] and mixed["mixed_configuration"]
    assert mixed["configuration"] == {} and mixed["series_key"] is None
    assert mixed["replicas"] == [
        {"lane_id": "lane-a", "configuration": {"max_num_seqs": 4, "max_num_batched_tokens": 2048}},
        {"lane_id": "lane-b", "configuration": {}},
    ]


def test_replica_reports_occupied_gpus_beside_its_configuration():
    active = snapshot()["runtime"]["lanes"][0]
    result = deployment_snapshot(
        snapshot(
            [{**active, "occupied_gpu_devices": " 1,2 "}, {**active, "lane_id": "lane-b", "occupied_gpu_devices": ""}]
        ),
        "test-model",
        online=True,
    )
    assert [replica.get("occupied_gpu_devices") for replica in result["replicas"]] == ["1,2", None]
    assert all("gpu_devices" not in replica["configuration"] for replica in result["replicas"])


def test_sleeping_lane_reports_configured_settings_but_no_live_measurement():
    live = snapshot()
    live["runtime"]["lanes"][0].update(runtime_state="sleeping", sleep_state="sleeping")
    sleeping = deployment_snapshot(live, "test-model", online=True, series_key="series")
    assert sleeping["status"] == "sleeping" and not sleeping["available"]
    assert sleeping["configured_settings"]["max_num_seqs"] == 4
    assert sleeping["configuration"] == {} and sleeping["series_key"] is None
    offline = deployment_snapshot(live, "test-model", online=False)
    assert offline["status"] == "offline" and offline["configured_settings"] == {}


@pytest.mark.parametrize("timestamp", [None, "invalid", "2020-01-01T00:00:00", "2020-01-01T00:00:00Z"])
def test_heartbeat_cannot_revalidate_old_or_unconfirmed_worker_report(timestamp):
    live = snapshot()
    live["runtime"]["timestamp"] = timestamp
    result = deployment_snapshot(live, "test-model", online=True)
    assert result["status"] == ("stale" if timestamp == "2020-01-01T00:00:00Z" else "waiting")
    assert result["replicas"] == [] and result["configuration"] == {} and not result["available"]


def test_removing_lane_and_initial_registration_do_not_count_as_serving():
    live = snapshot()
    live["first_status_received"] = False
    assert deployment_snapshot(live, "test-model", online=True)["status"] == "waiting"
    live["first_status_received"] = True
    live["runtime"]["lanes"][0]["transition"] = "stopping"
    result = deployment_snapshot(live, "test-model", online=True)
    assert result["status"] == "transitioning"
    assert result["active_replicas"] == 0 and result["configuration"] == {}


def test_configured_model_without_lane_reports_only_explicit_worker_settings():
    live = snapshot([])
    live["configured_models"] = ["test-model", "other"]
    live["runtime"]["configured_vllm_by_model"] = {
        "test-model": {"tensor_parallel_size": 2, "kv_cache_memory_bytes": 2048}
    }
    live["runtime"]["startup_gmu_by_model"] = {"test-model": {"gpu_memory_utilization": 0.9, "source": "derived"}}
    result = deployment_snapshot(live, "test-model", online=True)
    assert result["status"] == "configured" and result["configuration"] == {} and not result["replicas"]
    assert result["configured_settings"] == {"tensor_parallel_size": 2, "kv_cache_memory": 2048}
    assert deployment_snapshot(live, "other", online=True)["configured_settings"] == {}


def test_worker_flagged_engine_overrides_are_not_presented_as_live_settings():
    live = snapshot()
    lane = live["runtime"]["lanes"][0]
    lane["lane_config"]["vllm_config"].update(kv_cache_dtype="fp8", speculative_config="", enable_prefix_caching=True)
    lane["nightly_blocked_vllm_fields"] = ["kv_cache_dtype", "speculative_config", "enable_prefix_caching"]
    deployment = deployment_snapshot(live, "test-model", online=True)
    assert deployment["configuration"] == {"max_num_seqs": 4, "max_num_batched_tokens": 2048}


async def test_runtime_inspection_keeps_newest_observation_in_its_session_separate_from_routing(monkeypatch):
    registry = LogosNodeRuntimeRegistry()
    session = ProviderSession(provider_id=5, worker_id="worker", websocket=None)
    registry._sessions[5] = session
    pushed = snapshot()["runtime"]
    session.latest_runtime = pushed
    session.first_status_received = True
    middle = {**pushed, "timestamp": datetime.now(timezone.utc).isoformat(), "lanes": []}
    latest = {**middle, "timestamp": (datetime.now(timezone.utc) + timedelta(seconds=1)).isoformat()}
    probe = AsyncMock(return_value=middle)
    monkeypatch.setattr(registry, "send_command", probe)

    assert (await registry.inspect_runtime_snapshot(5, refresh=False))["runtime"] is pushed
    probe.assert_not_awaited()
    assert (await registry.inspect_runtime_snapshot(5, refresh=True))["runtime"] is middle
    assert (await registry.inspect_runtime_snapshot(5, refresh=False))["runtime"] is middle
    assert registry.peek_runtime_snapshot(5)["runtime"] is pushed
    assert session.runtime_status_count == 0
    session.latest_runtime = latest
    session.snapshot_version += 1
    assert (await registry.inspect_runtime_snapshot(5, refresh=True))["runtime"] is latest
    assert session.inspected_runtime is None

    probe.return_value = {"lanes": []}
    with pytest.raises(LogosNodeCommandError):
        await registry.inspect_runtime_snapshot(5, refresh=True)

    def reconnect(*args, **kwargs):
        registry._sessions[5] = ProviderSession(provider_id=5, worker_id="worker", websocket=None)
        return middle

    probe.side_effect = reconnect
    with pytest.raises(LogosNodeOfflineError):
        await registry.inspect_runtime_snapshot(5, refresh=True)


def test_live_lane_and_benchmark_capture_the_same_launched_controls():
    live = snapshot()
    lane = live["runtime"]["lanes"][0]
    lane["lane_config"]["vllm_config"].update(kv_cache_dtype="", speculative_config="")
    lane["nightly_blocked_vllm_fields"] = ["speculative_config"]
    lane["launch_settings"] = {"kv_cache_dtype": "auto", "speculative_config": NGRAM_CONFIG, "secret": "private"}
    lane["backend_metrics"] = {"resolved_kv_cache_dtype": "bfloat16"}
    result = deployment_snapshot(live, "test-model", online=True)
    serving = extract_serving_configuration(live, "test-model")
    assert result["configuration"] == serving
    assert serving["kv_cache_dtype"] == "auto" and serving["speculative_config"] == NGRAM_CONFIG
    assert "secret" not in serving and "resolved_kv_cache_dtype" not in serving
    assert result["resolved_kv_cache_dtype"] == result["replicas"][0]["resolved_kv_cache_dtype"] == "bfloat16"
    lane["launch_settings"] = {}
    serving = extract_serving_configuration(live, "test-model")
    assert "kv_cache_dtype" not in serving and "speculative_config" not in serving
    lane["launch_settings"] = {"speculative_config": "", "kv_cache_dtype": "private"}
    serving = extract_serving_configuration(live, "test-model")
    assert serving["speculative_config"] == "" and "kv_cache_dtype" not in serving
    del lane["launch_settings"]
    lane["nightly_blocked_vllm_fields"] = []
    lane["lane_config"]["vllm_config"]["speculative_config"] = None
    assert "speculative_config" not in extract_serving_configuration(live, "test-model")


def test_replicas_only_report_a_shared_resolved_precision_when_observed_for_all():
    live = snapshot()
    lane = live["runtime"]["lanes"][0]
    lane["backend_metrics"] = {"resolved_kv_cache_dtype": "float16"}
    other = {**lane, "lane_id": "other", "backend_metrics": {}}
    live["runtime"]["lanes"].append(other)
    result = deployment_snapshot(live, "test-model", online=True)
    assert "resolved_kv_cache_dtype" not in result and not result["mixed_configuration"]
    other["backend_metrics"]["resolved_kv_cache_dtype"] = "bfloat16"
    assert deployment_snapshot(live, "test-model", online=True)["mixed_configuration"]
