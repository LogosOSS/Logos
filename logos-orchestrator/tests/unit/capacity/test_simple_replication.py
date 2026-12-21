"""End-to-end planner cycles using worker reports and a mock command dispatcher."""

from dataclasses import replace
from datetime import datetime, timezone
from types import SimpleNamespace
from unittest.mock import AsyncMock

import pytest

from logos import CapacityPlanner
from logos.sdi.models import ModelProfile

from .test_best_first_scenarios import _lane, _MockFacade
from .test_queued_residency_fairness import _MockProvider, _two_gpu_snapshot
from .test_simple_residency import _simple


def _busy_worker(monkeypatch, *, free=95_000):
    from logos.capacity import capacity_planner as module

    model = "org/busy"
    lane = _lane(
        lane_id="planner-org_busy",
        model_name=model,
        active_requests=6,
        queue_waiting=1,
        gpu_devices="1",
        runtime_state="running",
    )
    lane = replace(lane, requests_running=5)
    profile = ModelProfile(
        model_name=model,
        engine="vllm",
        residency_source="calibrated",
        loaded_vram_mb=81_000,
        base_residency_mb=82_000,
        cold_load_time_s=9,
        wake_from_sleep_time_s=3,
        tensor_parallel_size=1,
    )
    provider = _MockProvider(
        1,
        "worker",
        lanes=[lane],
        profiles={model: profile},
        capabilities=[model],
        available_vram_mb=free + 15_000,
        total_vram_mb=192_000,
    )
    fixture = _simple(provider)
    planner = CapacityPlanner(
        logosnode_facade=fixture._facade, logosnode_registry=fixture._registry, demand_tracker=fixture._demand
    )
    planner._residency_policy = "simple"
    planner._replicate_on_free_vram = True
    planner._facade.queued_workloads = lambda model: []
    planner._facade.dispatch_headroom = lambda pid, model: 0
    planner._registry.lane_workloads.return_value = {}
    snapshot = _two_gpu_snapshot(free0=free, free1=15_000, total=96_000)
    snapshot["runtime"]["devices"]["devices"][1]["utilization_percent"] = 100
    snapshot["runtime"]["startup_gmu_by_model"] = {model: {"gpu_memory_utilization": 0.84}}
    planner._registry.peek_runtime_snapshot.return_value = snapshot
    planner._execute_action_with_confirmation = AsyncMock(return_value=True)
    planner.apply_lane_lock(1, lane.lane_id, True, 1)
    clock = SimpleNamespace(now=10_000.0)
    monkeypatch.setattr(module, "time", SimpleNamespace(monotonic=lambda: clock.now, time=lambda: clock.now))

    observations = {}

    async def cycle(seconds, revision, histogram=None):
        clock.now = 10_000.0 + seconds
        observed = observations.setdefault(revision, clock.now)
        snapshot["runtime"]["timestamp"] = datetime.fromtimestamp(observed, timezone.utc).isoformat()
        snapshot["runtime"]["lanes"] = [
            {
                "lane_id": lane.lane_id,
                "model": lane.model_name,
                "backend_metrics": {
                    "requests_running": lane.requests_running,
                    "queue_waiting": lane.queue_waiting,
                    "tpot_histogram": histogram,
                },
            }
            for lane in provider.lanes
        ]
        # Counter-only updates advance this revision without a new engine observation.
        planner._registry.peek_runtime_revision.return_value = ("session", seconds + 1)
        planner._execute_action_with_confirmation.reset_mock()
        await planner._run_cycle()
        return [call.args[0] for call in planner._execute_action_with_confirmation.await_args_list]

    return planner, provider, cycle


async def test_engine_waiter_triggers_after_measured_startup_cost_without_a_demand_score(monkeypatch):
    _, provider, cycle = _busy_worker(monkeypatch)
    provider.profiles["org/busy"].disk_size_bytes = 9000 * 1024**2
    assert await cycle(0, 1) == []
    assert await cycle(8, 2) == []
    actions = await cycle(9, 3)
    assert [(a.action, a.lane_id, a.params["gpu_devices"]) for a in actions] == [("load", "planner-org_busy-2", "0")]
    assert actions[0].projected_host_ram_mb == 9000


async def test_simple_does_not_count_stale_reports_or_separate_bursts_as_sustained_load(monkeypatch):
    _, provider, cycle = _busy_worker(monkeypatch)
    busy = provider.lanes[0]
    assert await cycle(0, 1) == []
    assert await cycle(2, 2) == []
    assert await cycle(10, 2) == []
    provider.lanes[0] = replace(busy, active_requests=1, requests_running=1, queue_waiting=0)
    assert await cycle(11, 3) == []
    provider.lanes[0] = busy
    assert await cycle(12, 4) == []
    assert await cycle(22, 5)


async def test_stale_report_breaks_the_pressure_window(monkeypatch):
    _, _, cycle = _busy_worker(monkeypatch)
    assert await cycle(0, 1) == []
    assert await cycle(40, 1) == []
    assert await cycle(41, 2) == []
    assert await cycle(50, 3)


@pytest.mark.parametrize("state", ["sleeping", "running", "starting", "error"])
async def test_simple_wakes_a_standby_and_respects_unavailable_or_occupied_gpus(monkeypatch, state):
    _, provider, cycle = _busy_worker(monkeypatch)
    provider.lanes.append(
        _lane(
            lane_id="standby",
            model_name=provider.lanes[0].model_name,
            gpu_devices="0",
            runtime_state=state,
            sleep_state="sleeping" if state == "sleeping" else "awake",
            active_requests=6 if state == "running" else 0,
        )
    )
    assert await cycle(0, 1) == []
    actions = await cycle(10, 2)
    assert [(a.action, a.lane_id) for a in actions] == ([("wake", "standby")] if state == "sleeping" else [])


@pytest.mark.parametrize(
    "block",
    [
        "disabled",
        "reserved",
        "cooldown",
        "loading",
        "worker_lock",
        "headroom",
        "missing_profile",
        "wake_cooldown",
        "same_gpu",
    ],
)
async def test_simple_second_lane_respects_admission_and_existing_capacity(monkeypatch, block):
    planner, provider, cycle = _busy_worker(monkeypatch)
    lane = provider.lanes[0]
    if block == "disabled":
        planner._replicate_on_free_vram = False
    elif block == "reserved":
        planner._restoring_gpu_claims = lambda: {1: {0}}
    elif block == "cooldown":
        planner._lane_load_failure_until[(1, "planner-org_busy-2")] = 11_000
    elif block == "loading":
        planner._inflight_load_lane_ids[1] = {"extra": (lane.model_name, None)}
    elif block == "worker_lock":
        planner.apply_lane_lock(1, "*", True, 1)
    elif block == "headroom":
        provider.lanes[0] = replace(lane, queue_waiting=0, requests_running=6, gpu_cache_usage_percent=99)
    elif block == "missing_profile":
        provider.profiles.clear()
    elif block == "wake_cooldown":
        provider.lanes.append(
            _lane(lane_id="parked", model_name=lane.model_name, runtime_state="sleeping", sleep_state="sleeping")
        )
        planner._lane_wake_failure_until[(1, "parked")] = 11_000
    elif block == "same_gpu":
        provider.lanes[0] = replace(lane, gpu_devices="0")
    assert await cycle(0, 1) == []
    assert await cycle(10, 2) == []


async def test_replica_yields_to_an_operator_lock_wake_on_the_spare_gpu(monkeypatch):
    planner, provider, cycle = _busy_worker(monkeypatch)
    assert await cycle(0, 1) == []
    provider.lanes.append(
        _lane(lane_id="pinned", model_name="other", runtime_state="sleeping", sleep_state="sleeping", gpu_devices="0")
    )
    planner.apply_lane_lock(1, "pinned", True, 1)
    actions = await cycle(10, 2)
    assert [(a.action, a.lane_id) for a in actions] == [("wake", "pinned")]


async def test_simple_second_lane_never_reclaims_an_idle_gpu(monkeypatch):
    planner, provider, cycle = _busy_worker(monkeypatch, free=70_000)
    provider.lanes.append(_lane(lane_id="idle", model_name="other", gpu_devices="0"))
    planner._lane_loaded_at[(1, "idle")] = 9_500
    assert await cycle(0, 1) == []
    assert await cycle(10, 2) == []


@pytest.mark.parametrize("calibrated", [True, False])
async def test_simple_first_lane_waiter_precedes_second_lane_even_when_blocked(monkeypatch, calibrated):
    planner, provider, cycle = _busy_worker(monkeypatch)
    assert await cycle(0, 1) == []
    provider.capabilities.append("cold")
    provider.queue_depths["cold"] = 1
    planner._facade.get_oldest_queued_at_by_model_name = lambda model, pid: 10_005 if model == "cold" else None
    if calibrated:
        provider.profiles["cold"] = ModelProfile(
            model_name="cold",
            engine="vllm",
            residency_source="calibrated",
            loaded_vram_mb=40_000,
            base_residency_mb=40_000,
        )
    actions = await cycle(10, 2)
    assert [(a.action, a.model_name) for a in actions] == ([("load", "cold")] if calibrated else [])


def _histogram(completed, slow=True):
    return {"0.01": 1000 if slow else 1000 + completed, "0.05": 1000 + completed, "+Inf": 1000 + completed}


@pytest.mark.parametrize("streams,slow,expected", [(1, True, False), (2, True, True), (8, False, False)])
async def test_empty_queues_require_a_measured_slowdown_across_concurrent_requests(
    monkeypatch, streams, slow, expected
):
    planner, provider, cycle = _busy_worker(monkeypatch)
    provider.lanes[0] = replace(
        provider.lanes[0],
        queue_waiting=0,
        active_requests=streams,
        requests_running=streams,
        num_parallel=1,
        gpu_cache_usage_percent=99,
    )
    planner._facade.dispatch_headroom = lambda pid, model: 1
    assert await cycle(0, 1, _histogram(0)) == []
    assert await cycle(2, 2, _histogram(1, slow)) == []
    actions = await cycle(22, 3, _histogram(2, slow))
    assert bool(actions) == expected


@pytest.mark.parametrize("available,expected", [(0, True), (2, False)])
async def test_live_dispatch_headroom_discounts_the_same_decode_slowdown(monkeypatch, available, expected):
    planner, provider, cycle = _busy_worker(monkeypatch)
    provider.lanes[0] = replace(provider.lanes[0], queue_waiting=0, active_requests=2, requests_running=2)
    planner._facade.dispatch_headroom = lambda pid, model: available
    assert await cycle(0, 1, _histogram(0)) == []
    assert await cycle(1, 2, _histogram(1)) == []
    actions = await cycle(13, 3, _histogram(2))
    assert bool(actions) == expected


async def test_blocked_standby_does_not_hide_a_spare_card(monkeypatch):
    _, provider, cycle = _busy_worker(monkeypatch)
    provider.lanes.append(
        _lane(
            lane_id="parked",
            model_name=provider.lanes[0].model_name,
            gpu_devices="1",
            runtime_state="sleeping",
            sleep_state="sleeping",
        )
    )
    assert await cycle(0, 1) == []
    actions = await cycle(9, 2)
    assert [(a.action, a.params["gpu_devices"]) for a in actions] == [("load", "0")]


def _add_peer(planner, provider, *, cold=5, context=65536):
    model = provider.lanes[0].model_name
    peer = replace(
        provider,
        provider_id=2,
        lanes=[],
        profiles={model: replace(provider.profiles[model], cold_load_time_s=cold, max_context_length=context)},
    )
    facade = _MockFacade([provider, peer])
    facade.get_oldest_queued_at_by_model_name = lambda model, pid: None
    facade.get_model_last_activity = lambda pid, model: None
    facade.queued_workloads = lambda model: []
    facade.dispatch_headroom = lambda pid, model: 0
    planner._facade = facade
    return peer


@pytest.mark.parametrize("allowed,context,chosen", [({1, 2}, 8000, 2), ({1}, 8000, 1), ({1, 2}, 90000, 1)])
async def test_choose_fastest_eligible_worker_for_the_request_context(monkeypatch, allowed, context, chosen):
    planner, provider, cycle = _busy_worker(monkeypatch)
    _add_peer(planner, provider)
    lane = provider.lanes[0]
    planner._registry.lane_workloads.return_value = {lane.lane_id: [(frozenset(allowed), context)]}
    assert await cycle(0, 1) == []
    actions = await cycle(9, 2)
    assert [(a.action, a.provider_id) for a in actions] == [("load", chosen)]


@pytest.mark.parametrize("waiting,expected", [(1, True), (0, False)])
async def test_third_lane_on_another_worker_only_when_both_existing_lanes_have_backlog(monkeypatch, waiting, expected):
    planner, provider, cycle = _busy_worker(monkeypatch)
    _add_peer(planner, provider)
    first = provider.lanes[0]
    provider.lanes.append(replace(first, lane_id="second", gpu_devices="0", queue_waiting=waiting))
    planner._registry.lane_workloads.return_value = {
        lane.lane_id: [(frozenset({1, 2}), 100)] for lane in provider.lanes
    }
    assert await cycle(0, 1) == []
    actions = await cycle(3, 2)
    assert [a.provider_id for a in actions] == ([2] if expected else [])
    assert await cycle(4, 3) == []


async def test_eligible_scheduler_backlog_is_counted_once_and_uses_learned_worker_time(monkeypatch):
    from logos.pipeline.ettft_estimator import ReadinessTier

    planner, provider, cycle = _busy_worker(monkeypatch)
    peer = _add_peer(planner, provider)
    lane = provider.lanes[0] = replace(provider.lanes[0], queue_waiting=0)
    peer.lanes.append(lane)
    planner._facade.queued_workloads = lambda model: [(frozenset({2}), 900)]
    planner._simple_latency.record_overhead(lane.model_name, 2, ReadinessTier.COLD, 12.0)
    assert await cycle(0, 1) == []
    assert await cycle(8, 2) == []
    actions = await cycle(12, 3)
    assert [a.provider_id for a in actions] == [2]
