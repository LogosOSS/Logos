"""Simple sleep-aware planning: FIFO activation, LRU victims and no preemption."""

from dataclasses import replace
from datetime import datetime
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock

import pytest

from logos import CapacityPlanner
from logos.queue import Priority, PriorityQueueManager
from logos.sdi.logosnode_facade import LogosNodeSchedulingDataFacade
from logos.sdi.models import ModelProfile

from .test_best_first_scenarios import _lane
from .test_queued_residency_fairness import _MockProvider, _planner, _profile, _two_gpu_snapshot
from .test_residency_policy import _evict_one, _setup


def _simple(provider, scores=None, arrivals=None):
    planner = _planner(provider, scores or {}, snapshot=_two_gpu_snapshot(free0=48_000, free1=48_000))
    planner._residency_policy = "simple"
    planner._facade.get_oldest_queued_at_by_model_name = lambda model, pid: (arrivals or {}).get(model)
    return planner


@pytest.mark.parametrize("raw", ["simple", "SIMPLE", " simple "])
def test_accepts_simple(raw):
    assert CapacityPlanner._parse_residency_policy(raw) == "simple"


def test_simple_uses_lru_victims():
    planner, provider = _setup("simple")
    assert _evict_one(planner, provider) == "Hot"


def test_fifo_beats_queue_size_and_historical_demand():
    provider = _MockProvider(
        1,
        "worker",
        profiles={m: _profile(40_000) for m in ["old", "new"]},
        capabilities=["old", "new"],
        available_vram_mb=96_000,
        queue_depths={"old": 1, "new": 20},
    )
    planner = _simple(provider, {"old": 0.0, "new": 100.0}, {"old": 10, "new": 20})
    actions = planner._compute_demand_actions(1, [])
    assert [a.model_name for a in actions if a.action == "load"] == ["old", "new"]


def test_fifo_cycle_does_not_reuse_stale_victims():
    provider = _MockProvider(
        1,
        "worker",
        profiles={m: _profile(40_000) for m in ["old", "new"]},
        capabilities=["new", "old"],
        available_vram_mb=96_000,
        queue_depths={"old": 1, "new": 20},
    )
    planner = _simple(provider, {"new": 100.0}, {"old": 10, "new": 20})
    actions = planner._compute_simple_cycle_actions([1], set(), {}, {})
    assert [a.model_name for a in actions if a.action == "load"] == ["old"]


def test_simple_does_not_load_from_historical_demand_alone():
    provider = _MockProvider(
        1, "worker", profiles={"model": _profile(40_000)}, capabilities=["model"], available_vram_mb=96_000
    )
    planner = _simple(provider, {"model": 100.0})
    assert planner._compute_demand_actions(1, []) == []


def test_simple_does_not_add_demand_replicas():
    lane = _lane(lane_id="a", model_name="model")
    provider = _MockProvider(
        1,
        "worker",
        lanes=[lane],
        profiles={"model": _profile(40_000)},
        capabilities=["model"],
        available_vram_mb=96_000,
        queue_depths={"model": 20},
    )
    planner = _simple(provider, {"model": 100.0}, {"model": 10})
    assert planner._compute_demand_actions(1, [lane]) == []


def test_simple_never_initiates_busy_drain():
    planner = CapacityPlanner.__new__(CapacityPlanner)
    planner._residency_policy = "simple"
    assert planner._compute_demand_drain_actions(1, []) == []
    assert not planner._should_initiate_drain(1, None, None, {})


@pytest.mark.parametrize("field", ["active_requests", "requests_running", "queue_waiting"])
def test_final_sleep_check_refuses_busy_lane(field):
    planner = CapacityPlanner.__new__(CapacityPlanner)
    lane = {"lane_id": "a", "active_requests": 0, "backend_metrics": {}}
    if field == "active_requests":
        lane[field] = 1
    else:
        lane["backend_metrics"][field] = 1
    planner._registry = MagicMock()
    planner._registry.peek_runtime_snapshot.return_value = {"runtime": {"lanes": [lane]}}
    assert not planner._lane_is_idle_now(1, "a")


def test_final_sleep_check_accepts_idle_lane_and_refuses_missing_snapshot():
    planner = CapacityPlanner.__new__(CapacityPlanner)
    planner._registry = MagicMock()
    planner._registry.peek_runtime_snapshot.return_value = {"runtime": {"lanes": [{"lane_id": "a"}]}}
    assert planner._lane_is_idle_now(1, "a")
    planner._registry.peek_runtime_snapshot.return_value = None
    assert not planner._lane_is_idle_now(1, "a")


def test_first_waiting_uses_arrival_instead_of_priority_and_respects_affinity():
    queue = PriorityQueueManager()
    first = queue.enqueue("older-low", 1, priority=Priority.LOW)
    pinned = queue.enqueue(None, 1, priority=Priority.HIGH, provider_affinity=2)
    last = queue.enqueue("newer-high", 1, priority=Priority.HIGH)
    for entry, at in [(first, 10), (pinned, 5), (last, 20)]:
        queue.get_entry_info(entry).enqueue_time = datetime.fromtimestamp(at)
    facade = LogosNodeSchedulingDataFacade.__new__(LogosNodeSchedulingDataFacade)
    facade.queue_manager = queue
    facade._providers = {
        1: SimpleNamespace(_model_id_to_name={1: "model"}),
        2: SimpleNamespace(_model_id_to_name={1: "model"}),
    }
    planner = CapacityPlanner.__new__(CapacityPlanner)
    planner._facade = facade
    assert planner._first_waiting_at(1, "model") == 10
    assert planner._first_waiting_at(2, "model") == 5
    assert queue.dequeue(1, provider_id=1) == "newer-high"
    assert queue.get_entry_info(last) is None
    assert queue.get_entry_info(first) is not None
    assert planner._first_waiting_at(1, "model") == 10
    queue.remove(first)
    assert planner._first_waiting_at(1, "model") == float("inf")


@pytest.mark.parametrize("active", [0, 1])
def test_simple_preserves_queued_capacity_safety(monkeypatch, active):
    from logos.capacity import capacity_planner as module

    from .test_queued_residency_fairness import COLD, FINISHED, _contention_scenario

    monkeypatch.setattr(module.time, "time", lambda: 10_000.0)
    planner, provider = _contention_scenario(
        finished_score=0.58, cold_score=0.34, cold_queue=1, now=10_000.0, other_active_requests=active
    )
    planner._residency_policy = "simple"
    planner._facade.get_oldest_queued_at_by_model_name = lambda model, pid: 9_900 if model == COLD else None
    actions = planner._validate_vram_budget(planner._compute_demand_actions(1, provider.lanes))
    kinds = [(a.action, a.model_name) for a in actions]
    assert ("wake", FINISHED) not in kinds
    assert (("load", COLD) in kinds) == (active == 0)


@pytest.mark.parametrize("sleeping", [False, True])
def test_simple_bypasses_contention_ratio_for_waiting_request(monkeypatch, sleeping):
    from logos.capacity import capacity_planner as module

    from .test_queued_residency_fairness import COLD, VICTIM_A, VICTIM_B
    from .test_queued_residency_fairness import _lane as fairness_lane
    from .test_residency_policy import TestLruRatioBypass

    monkeypatch.setattr(module.time, "time", lambda: 10_000.0)
    provider = TestLruRatioBypass()._sum_gate_provider()
    provider.queue_depths[COLD] = 1
    if sleeping:
        provider.lanes.append(
            fairness_lane(
                lane_id="target",
                model_name=COLD,
                runtime_state="sleeping",
                sleep_state="sleeping",
                effective_vram_mb=500,
                gpu_devices="0,1",
            )
        )
    planner = _planner(
        provider, scores={COLD: 0.0, VICTIM_A: 1.5, VICTIM_B: 1.5}, snapshot=_two_gpu_snapshot(free0=5_500, free1=5_500)
    )
    planner._residency_policy = "simple"
    planner._facade.get_oldest_queued_at_by_model_name = lambda model, pid: 9_900 if model == COLD else None
    for lane in provider.lanes:
        planner._lane_loaded_at[(1, lane.lane_id)] = 9_000
    actions = planner._compute_demand_actions(1, provider.lanes)
    assert ("wake" if sleeping else "load", COLD) in [(a.action, a.model_name) for a in actions]


def test_simple_retains_tenure_and_failed_wake_backoff(monkeypatch):
    from logos.capacity import capacity_planner as module

    from .test_queued_residency_fairness import COLD, FINISHED, _contention_scenario

    monkeypatch.setattr(module.time, "time", lambda: 10_000.0)
    planner, provider = _contention_scenario(finished_score=0.58, cold_score=0.34, cold_queue=1, now=10_000.0)
    planner._residency_policy = "simple"
    planner._facade.get_oldest_queued_at_by_model_name = lambda model, pid: 9_900 if model == COLD else None
    planner._lane_loaded_at[(1, "lane-other")] = 9_999
    assert not any(a.action == "load" for a in planner._compute_demand_actions(1, provider.lanes))
    provider.queue_depths = {FINISHED: 1}
    planner._lane_wake_failure_until[(1, "lane-finished")] = 10_010
    assert not any(a.action == "wake" for a in planner._compute_demand_actions(1, provider.lanes))


def test_simple_fifo_across_workers_does_not_follow_provider_iteration_order():
    from .test_best_first_scenarios import _MockFacade
    from .test_best_first_scenarios import _MockProvider as Provider

    first = Provider(
        provider_id=1, name="first", capabilities=["new"], profiles={"new": _profile(40_000)}, available_vram_mb=96_000
    )
    second = Provider(
        provider_id=2, name="second", capabilities=["old"], profiles={"old": _profile(40_000)}, available_vram_mb=96_000
    )
    planner = _simple(_MockProvider(1, "worker"))
    planner._facade = _MockFacade([first, second])
    planner._facade.get_scheduler_queue_depth_by_model_name = lambda model, pid: int(
        (pid, model) in {(1, "new"), (2, "old")}
    )
    planner._facade.get_oldest_queued_at_by_model_name = lambda model, pid: {"old": 10, "new": 20}[model]
    actions = planner._compute_simple_cycle_actions([1, 2], set(), {}, {})
    assert [(a.model_name, a.provider_id) for a in actions if a.action == "load"] == [("old", 2), ("new", 1)]


@pytest.mark.parametrize(
    "engine,mode,device",
    [
        ("mlx", "metal", {"kind": "metal", "device_id": "0", "extra": {"unified_memory": True}}),
        (
            "vllm",
            "cuda",
            {"kind": "nvidia", "device_id": "GPU-a", "extra": {"index": 0}, "health": "degraded"},
        ),
    ],
)
def test_ordinary_cold_load_uses_memory_readings_with_empty_restore_pool(engine, mode, device):
    model = "org/model"
    profile = ModelProfile(model_name=model, engine=engine, residency_source="calibrated", loaded_vram_mb=20_000)
    provider = _MockProvider(
        1, "worker", profiles={model: profile}, capabilities=[model], available_vram_mb=48_000, queue_depths={model: 1}
    )
    planner = _simple(provider, arrivals={model: 10})
    planner._registry.peek_runtime_snapshot.return_value = {
        "runtime": {
            "lanes": [],
            "devices": {
                "mode": mode,
                "devices": [{**device, "memory_total_mb": 49_000, "memory_free_mb": 48_000}],
            },
            "restore_gpu_pool_by_model": {model: []},
        }
    }
    actions = planner._compute_simple_cycle_actions([1], set(), {}, {})
    admitted = planner._validate_vram_budget(actions)
    assert [(a.action, a.model_name, a.restore, a.params["gpu_devices"]) for a in admitted] == [
        ("load", model, False, "0")
    ]


@pytest.mark.parametrize("pool,free1,expected", [([0, 1], 49136, ["1"]), ([0], 49136, []), ([0, 1], 20945, [])])
async def test_simple_cycle_dispatches_one_feasible_saved_lane_for_waiting_requests(pool, free1, expected):
    model, lane_id = "org/embed", "planner-org_embed"
    provider = _MockProvider(
        1,
        "worker",
        profiles={model: _profile(20000)},
        capabilities=[model],
        available_vram_mb=20945 + free1,
        queue_depths={model: 14},
    )
    fixture = _simple(provider, arrivals={model: 10})
    planner = CapacityPlanner(
        logosnode_facade=fixture._facade, logosnode_registry=fixture._registry, demand_tracker=fixture._demand
    )
    planner._residency_policy = "simple"
    snapshot = _two_gpu_snapshot(free0=20945, free1=free1, total=49136)
    runtime = snapshot["runtime"]
    runtime["restore_gpu_pool_by_model"] = {model: pool}
    runtime["startup_gmu_by_model"] = {model: {"gpu_memory_utilization": 0.5}}
    for device in runtime["devices"]["devices"]:
        device["name"] = "Card A"
    planner._registry.peek_runtime_snapshot.return_value = snapshot
    planner.apply_lane_lock(
        1,
        lane_id,
        True,
        1,
        {lane_id: {"lane_config": {"model": model, "gpu_devices": "0", "lane_id": lane_id}, "sleeping": False}},
    )
    planner._execute_action_with_confirmation = AsyncMock(return_value=True)
    await planner._run_cycle()
    calls = [c.args[0] for c in planner._execute_action_with_confirmation.await_args_list]
    assert [(a.lane_id, a.params["gpu_devices"]) for a in calls] == [(lane_id, gpu) for gpu in expected]


def _busy_worker(monkeypatch, *, free=95_000):
    from logos.capacity import capacity_planner as module

    model = "org/busy"
    lane = _lane(
        lane_id="planner-org_busy", model_name=model, active_requests=6, gpu_devices="1", runtime_state="running"
    )
    profile = ModelProfile(
        model_name=model,
        engine="vllm",
        residency_source="calibrated",
        loaded_vram_mb=81_000,
        base_residency_mb=82_000,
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
    snapshot = _two_gpu_snapshot(free0=free, free1=15_000, total=96_000)
    snapshot["runtime"]["startup_gmu_by_model"] = {model: {"gpu_memory_utilization": 0.84}}
    planner._registry.peek_runtime_snapshot.return_value = snapshot
    planner._execute_action_with_confirmation = AsyncMock(return_value=True)
    planner.apply_lane_lock(1, lane.lane_id, True, 1)
    clock = SimpleNamespace(now=10_000.0)
    monkeypatch.setattr(module, "time", SimpleNamespace(monotonic=lambda: clock.now, time=lambda: clock.now))

    async def cycle(seconds, revision):
        clock.now = 10_000.0 + seconds
        planner._registry.peek_runtime_revision.return_value = ("session", revision)
        planner._execute_action_with_confirmation.reset_mock()
        await planner._run_cycle()
        return [call.args[0] for call in planner._execute_action_with_confirmation.await_args_list]

    return planner, provider, cycle


async def test_simple_adds_a_second_lane_for_sustained_concurrency_without_queue_or_demand_score(monkeypatch):
    _, _, cycle = _busy_worker(monkeypatch)
    assert await cycle(0, 1) == []
    assert await cycle(2, 2) == []
    actions = await cycle(10, 3)
    assert [(a.action, a.lane_id, a.params["gpu_devices"]) for a in actions] == [("load", "planner-org_busy-2", "0")]


async def test_simple_does_not_count_stale_reports_or_separate_bursts_as_sustained_load(monkeypatch):
    _, provider, cycle = _busy_worker(monkeypatch)
    busy = provider.lanes[0]
    assert await cycle(0, 1) == []
    assert await cycle(2, 2) == []
    assert await cycle(10, 2) == []
    provider.lanes[0] = replace(busy, active_requests=3, requests_running=3, queue_waiting=1)
    assert await cycle(11, 3) == []
    provider.lanes[0] = busy
    assert await cycle(12, 4) == []
    assert await cycle(22, 5)


@pytest.mark.parametrize("state", ["sleeping", "running", "starting", "error"])
async def test_simple_reuses_a_sleeping_copy_and_does_not_add_a_third(monkeypatch, state):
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
        "wide",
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
    elif block == "wide":
        provider.lanes[0] = replace(lane, num_parallel=8)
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
