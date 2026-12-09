"""Tests for LogosNodeDataProvider parallel capacity.

This is the orchestrator's *local ledger* — how many requests it will hold
against one (model, worker) at a time. It is not the forwarding gate; that
lives in `evaluate_admission` and reads the live engine signals (see
`test_logosnode_admission.py`).

The two differ on `num_parallel`. The worker guarantees this concurrency at
*full context*, so it is a lower bound rather than a hard ceiling.
Measured: a dev lane reporting `num_parallel=4` served 23 concurrent
requests at 47% KV; a production lane reporting 1 served 8 at 78%. Used as a
ceiling it throttles by 5-8x. So the ledger keeps a loose ceiling and lets
admission do the real gating.
"""

import pytest

from logos.benchmarks.reservations import benchmark_reservations
from logos.queue import PriorityQueueManager
from logos.sdi.logosnode_facade import LogosNodeSchedulingDataFacade


def _lane(model: str, num_parallel: int, *, runtime_state: str = "loaded", queue_waiting: float = 0):
    return {
        "lane_id": f"lane-{model}-{num_parallel}",
        "model": model,
        "runtime_state": runtime_state,
        "vllm": True,
        "num_parallel": num_parallel,
        "backend_metrics": {"queue_waiting": queue_waiting, "requests_running": 0},
    }


def _facade_and_provider(
    monkeypatch,
    lanes,
    *,
    config=None,
    with_registry=True,
    model_ids=None,
    provider_id=13,
    model_name="m",
):
    """Build a facade + registered provider backed by a fake runtime registry."""

    class _FakeRegistry:
        def release_warm_lane(self, provider_id, request_id):
            pass

        @staticmethod
        def peek_runtime_snapshot(provider_id: int):  # noqa: ARG004
            return {"runtime": {"lanes": lanes}}

        @staticmethod
        def is_provider_online(provider_id: int) -> bool:  # noqa: ARG004
            return True

    monkeypatch.setattr(
        "logos.sdi.providers.logosnode_provider.LogosNodeDataProvider._load_provider_config",
        lambda self: dict(config or {}),
    )
    monkeypatch.setattr(
        "logos.sdi.providers.logosnode_provider.LogosNodeDataProvider._fetch_ps_data",
        lambda self: {"models": []},
    )

    facade = LogosNodeSchedulingDataFacade(
        PriorityQueueManager(), runtime_registry=_FakeRegistry() if with_registry else None
    )
    for model_id in model_ids or [1]:
        facade.register_model(model_id, "logosnode", "http://fake", model_name, 65536, provider_id=provider_id)
    return facade, facade._providers[provider_id]


def _provider(monkeypatch, lanes, *, config=None, with_registry=True, model_ids=None, provider_id=13, model_name="m"):
    """Build a registered provider backed by a fake runtime registry."""
    return _facade_and_provider(
        monkeypatch,
        lanes,
        config=config,
        with_registry=with_registry,
        model_ids=model_ids,
        provider_id=provider_id,
        model_name=model_name,
    )[1]


def test_a_vllm_lane_does_not_cap_the_ledger_at_its_full_context_guarantee(monkeypatch):
    """The number the lane reports is what it can guarantee with every
    request at full context. Real traffic runs far past it, so binding the
    ledger to it would throttle the lane rather than protect it."""
    provider = _provider(monkeypatch, [_lane("m", 4)])
    capacity, source = provider.get_parallel_capacity(1)
    assert capacity > 4
    assert source == "runtime"


def test_the_vllm_ledger_ceiling_is_the_same_whatever_the_lane_reports(monkeypatch):
    """Reporting 1 or 500 must not change the ledger — neither is a
    statement about how many requests the engine can actually hold."""
    tiny = _provider(monkeypatch, [_lane("m", 1)])
    huge = _provider(monkeypatch, [_lane("m", 500)])
    assert tiny.get_parallel_capacity(1) == huge.get_parallel_capacity(1)


def test_runtime_capacity_sums_across_matching_lanes(monkeypatch):
    """Two lanes hold more than one, whatever each reports."""
    one = _provider(monkeypatch, [_lane("m", 10)])
    two = _provider(monkeypatch, [_lane("m", 10), _lane("m", 10)])
    assert two.get_parallel_capacity(1)[0] == 2 * one.get_parallel_capacity(1)[0]


def test_an_unreported_vllm_lane_is_treated_like_any_other(monkeypatch):
    """0 means the worker has not parsed its startup line yet. Since the
    reported value is not used as a ceiling anyway, this is not a special
    case any more."""
    unreported = _provider(monkeypatch, [_lane("m", 0)])
    reported = _provider(monkeypatch, [_lane("m", 8)])
    assert unreported.get_parallel_capacity(1) == reported.get_parallel_capacity(1)


def test_runtime_capacity_skips_stopped_and_error_lanes(monkeypatch):
    provider = _provider(
        monkeypatch,
        [_lane("m", 10, runtime_state="stopped"), _lane("m", 10, runtime_state="error")],
    )
    assert provider._get_runtime_parallel_capacity(1) == (None, "default")
    assert provider.get_parallel_capacity(1) == (200, "default")
    assert provider.try_reserve_capacity(1, "r1") is False


@pytest.mark.parametrize("configured", [None, 1, 20, 200, 500])
def test_parallel_capacity_without_runtime_registry_ignores_stored_quota(monkeypatch, configured):
    provider = _provider(monkeypatch, [], with_registry=False, config={"parallel_capacity": configured})
    assert provider.get_parallel_capacity(1) == (200, "default")
    assert [provider.try_reserve_capacity(1, f"r{i}") for i in range(201)] == [True] * 200 + [False]


@pytest.mark.parametrize(
    "snapshot",
    [None, {}, {"runtime": None}, {"runtime": {"lanes": {"unexpected": "mapping"}}}, {"runtime": {"lanes": []}}],
)
def test_missing_or_unusable_runtime_uses_a_bounded_fallback_not_the_stored_quota(monkeypatch, snapshot):
    provider = _provider(monkeypatch, [], config={"parallel_capacity": 1})
    monkeypatch.setattr(provider._runtime_registry, "peek_runtime_snapshot", lambda provider_id: snapshot)
    assert provider.get_parallel_capacity(1) == (200, "default")


def test_unknown_model_has_no_runtime_capacity_or_ready_lane(monkeypatch):
    provider = _provider(monkeypatch, [_lane("m", 4)], config={"parallel_capacity": 1})
    assert provider.get_parallel_capacity(999) == (200, "default")
    assert provider.try_reserve_capacity(999, "unknown-model") is False


@pytest.mark.parametrize("configured", [None, 1, 20, 200, 500])
def test_stored_provider_quota_does_not_override_live_lane_capacity(monkeypatch, configured):
    provider = _provider(monkeypatch, [_lane("m", 10), _lane("m", 4)], config={"parallel_capacity": configured})
    assert provider.get_parallel_capacity(1) == (400, "runtime")
    debug = provider.get_debug_state()[1]
    assert debug["max_capacity"] == 400
    assert debug["capacity_source"] == "runtime"
    assert debug["lane_parallel"] == 14


def test_runtime_ledger_ignores_other_models_and_failed_lanes(monkeypatch):
    provider = _provider(
        monkeypatch,
        [
            _lane("m", 10),
            _lane("other", 10),
            _lane("m", 10, runtime_state="stopped"),
            _lane("m", 10, runtime_state="error"),
        ],
        config={"parallel_capacity": 20},
    )
    assert provider.get_parallel_capacity(1) == (200, "runtime")


@pytest.mark.parametrize("runtime_state", ["stopped", "error", "sleeping", "loading"])
def test_ignoring_the_stored_quota_does_not_admit_an_unready_model(monkeypatch, runtime_state):
    provider = _provider(monkeypatch, [_lane("m", 10, runtime_state=runtime_state)], config={"parallel_capacity": 1})
    assert provider.try_reserve_capacity(1, "r1") is False
    assert provider.get_active_count(1) == 0


def test_reserve_capacity_enforces_the_runtime_ledger_limit(monkeypatch):
    """The ledger remains finite even when the sampled engine budget is larger."""
    provider = _provider(monkeypatch, [_lane("m", 500)], config={"parallel_capacity": 2})
    assert [provider.try_reserve_capacity(1, f"r{i}") for i in range(201)] == [True] * 200 + [False]
    assert provider.get_active_count(1) == 200

    provider.decrement_active(1, request_id="r1")
    assert provider.try_reserve_capacity(1, "r200") is True
    assert provider.get_active_count(1) == 200


def test_the_ledger_ceiling_does_not_follow_a_low_reported_concurrency(monkeypatch):
    """Regression for the 5-8x throttle: the exact production shape, where
    the lane reports 1 and the engine happily runs 8.

    Concerns the ledger only. What paces those 8 out is the between-snapshot
    forward budget, which releases on each worker report — see
    `test_logosnode_admission.py`.
    """
    provider = _provider(monkeypatch, [_lane("m", 1)])
    assert provider.get_parallel_capacity(1)[0] >= 8


def test_reserve_capacity_refuses_on_backend_queue_pressure(monkeypatch):
    # Worker limit not yet reached, but the engine queue is saturated:
    # refuse here so the request waits at orchestrator level.
    provider = _provider(monkeypatch, [_lane("m", 10, queue_waiting=9)])
    assert provider.try_reserve_capacity(1, "r1") is False
    assert provider.get_active_count(1) == 0


# ---------------------------------------------------------------------------
# The in-flight ledger, split by caller key
# ---------------------------------------------------------------------------


def test_the_in_flight_ledger_is_split_by_caller_key(monkeypatch):
    """`active` says how busy a model is; the split says *who* is keeping it
    busy. A key whose sessions fan out into several concurrent requests
    holds several of the model's slots, and the total alone cannot say so."""
    provider = _provider(monkeypatch, [_lane("m", 8)])
    provider.increment_active(1, request_id="r1", api_key_id=7)
    provider.increment_active(1, request_id="r2", api_key_id=7)
    provider.increment_active(1, request_id="r3", api_key_id=9)

    assert provider.get_active_count(1) == 3
    assert provider.get_debug_state()[1]["active_by_api_key"] == {"7": 2, "9": 1}


def test_the_split_cannot_outrun_the_total(monkeypatch):
    """A request that starts without a key still counts for the model; the
    split is a slice of the total, never something that can push it past
    what the model itself reports."""
    provider = _provider(monkeypatch, [_lane("m", 8)])
    provider.increment_active(1, request_id="r1", api_key_id=7)
    provider.increment_active(1, request_id="r2")

    state = provider.get_debug_state()[1]
    assert state["active"] == 2
    assert sum(state["active_by_api_key"].values()) <= state["active"]
    assert state["active_by_api_key"] == {"7": 1}


def test_a_completion_uncounts_the_key_that_started_it(monkeypatch):
    """The key is recorded with the request at the start, so a completion
    that arrives without one still un-counts the right key — and the split
    empties with the total."""
    provider = _provider(monkeypatch, [_lane("m", 8)])
    provider.increment_active(1, request_id="r1", api_key_id=7)
    provider.decrement_active(1, request_id="r1")

    assert provider.get_active_count(1) == 0
    assert provider.get_debug_state()[1]["active_by_api_key"] == {}


def test_a_completion_without_a_recorded_key_uses_the_callers(monkeypatch):
    provider = _provider(monkeypatch, [_lane("m", 8)])
    provider.increment_active(1, request_id="r1")
    provider.decrement_active(1, request_id="r1", api_key_id=9)

    assert provider.get_active_count(1) == 0
    assert provider.get_debug_state()[1]["active_by_api_key"] == {}


def test_a_stray_completion_cannot_run_the_split_negative(monkeypatch):
    """The clamp the total has always had: a completion with no matching
    start reads as zero, for the model and for every key on it."""
    provider = _provider(monkeypatch, [_lane("m", 8)])
    provider.decrement_active(1, api_key_id=7)

    assert provider.get_active_count(1) == 0
    assert provider.get_debug_state()[1]["active_by_api_key"] == {}


def test_track_active_request_counts_the_key_only_when_it_said_to(monkeypatch):
    provider = _provider(monkeypatch, [_lane("m", 8)])
    provider.track_active_request("r1", 1, increment_active=True, api_key_id=7)
    provider.track_active_request("r2", 1, increment_active=False, api_key_id=9)

    state = provider.get_debug_state()[1]
    assert state["active"] == 1
    assert state["active_by_api_key"] == {"7": 1}


def test_a_reserved_request_still_attributes_its_caller_key(monkeypatch):
    """Reservation books the model total before the key is known.

    ``track_active_request`` must still record the key without bumping the
    total again — otherwise the runner discounts none of its in-flight load.
    """
    provider = _provider(monkeypatch, [_lane("m", 8)])
    assert provider.try_reserve_capacity(1, "r1") is True
    assert provider.get_active_count(1) == 1
    assert provider.get_debug_state()[1]["active_by_api_key"] == {}

    provider.track_active_request("r1", 1, increment_active=False, api_key_id=7)

    state = provider.get_debug_state()[1]
    assert state["active"] == 1
    assert state["active_by_api_key"] == {"7": 1}

    provider.decrement_active(1, request_id="r1")
    assert provider.get_active_count(1) == 0
    assert provider.get_debug_state()[1]["active_by_api_key"] == {}


def test_queued_ownership_is_split_by_caller_key(monkeypatch):
    provider = _provider(monkeypatch, [_lane("m", 8)])
    provider.queue_manager.enqueue(object(), model_id=1, api_key_id=7)
    provider.queue_manager.enqueue(object(), model_id=1, api_key_id=7)
    provider.queue_manager.enqueue(object(), model_id=1, api_key_id=9)
    provider.queue_manager.enqueue(object(), model_id=1)  # unknown caller

    state = provider.get_debug_state()[1]
    assert state["queue_depth"] == 4
    assert state["queued_by_api_key"] == {"7": 2, "9": 1}


def test_debug_state_keeps_benchmark_ownership_separate_from_other_requests(monkeypatch):
    facade, provider = _facade_and_provider(monkeypatch, [_lane("m", 8)])
    job_id = 4403
    provider.queue_manager.enqueue(object(), model_id=1, api_key_id=7)
    provider.queue_manager.enqueue(object(), model_id=1)
    entry = provider.queue_manager.enqueue(object(), model_id=1, api_key_id=-job_id, provider_affinity=13)
    facade.on_request_start("user", 1, 13, api_key_id=7)
    facade.on_request_begin_processing("user")

    def debug():
        return facade.debug_state()["providers"]["13"]["models"][1]

    assert debug()["benchmark_reserved"] is False
    benchmark_reservations.reserve(13, "m", job_id)
    try:
        benchmark_reservations.register_request(13, "m", job_id, "sample")
        facade.on_request_start("sample", 1, 13, api_key_id=-job_id)
        facade.on_request_begin_processing("sample")
        state = debug()
        assert state["benchmark_reserved"] is True
        assert state["active"] == 2
        assert state["benchmark_active"] == 1
        assert state["queue_depth"] == 3
        assert state["benchmark_queue_depth"] == 1

        assert provider.queue_manager.remove(entry)
        facade.on_request_complete("sample", was_cold_start=False, duration_ms=10)
        assert debug()["active"] == 1
        assert debug()["benchmark_active"] == 0
        assert debug()["queue_depth"] == 2
        assert debug()["benchmark_queue_depth"] == 0
    finally:
        benchmark_reservations.release(job_id)

    assert debug()["benchmark_reserved"] is False


def test_removing_a_model_drops_its_split(monkeypatch):
    provider = _provider(monkeypatch, [_lane("m", 8)], model_ids=[1, 2])
    provider.increment_active(1, request_id="r1", api_key_id=7)
    provider.set_registered_models({2: "m"})

    assert 1 not in provider.get_debug_state()
    assert provider.get_debug_state()[2]["active_by_api_key"] == {}


def test_request_events_carry_the_key_from_start_to_completion(monkeypatch):
    """The split is built from what the request's start recorded, and the
    key travels with the request: the start stores it, the processing start
    counts it, and the completion un-counts it — no caller has to remember
    it in between."""
    facade, provider = _facade_and_provider(monkeypatch, [_lane("m", 8)])

    facade.on_request_start("r1", 1, 13, priority="normal", api_key_id=7)
    facade.on_request_begin_processing("r1", increment_active=True, provider_id=13)
    assert provider.get_debug_state()[1]["active_by_api_key"] == {"7": 1}

    facade.on_request_complete("r1", was_cold_start=False, duration_ms=10.0, provider_id=13)
    assert provider.get_active_count(1) == 0
    assert provider.get_debug_state()[1]["active_by_api_key"] == {}


# ---------------------------------------------------------------------------
# What the lanes guarantee, and what an offline worker holds
# ---------------------------------------------------------------------------


class _OfflineRegistry:
    """A registry the worker has disconnected from: no session, no snapshot."""

    @staticmethod
    def peek_runtime_snapshot(provider_id: int):  # noqa: ARG004
        return None


def test_lane_parallel_is_what_the_live_lanes_guarantee(monkeypatch):
    """The scheduler's ledger stays loose; the debug state also reports the
    concurrency the lanes guarantee, so a consumer that must yield before the
    engine queues can measure against the slots the lane pages show."""
    provider = _provider(monkeypatch, [_lane("m", 2), _lane("m", 3), _lane("m", 4, runtime_state="stopped")])

    state = provider.get_debug_state()[1]
    assert state["lane_parallel"] == 5
    assert state["max_capacity"] > state["lane_parallel"]


def test_lane_parallel_is_zero_until_a_lane_reports_it(monkeypatch):
    provider = _provider(monkeypatch, [_lane("m", 0)])

    assert provider.get_debug_state()[1]["lane_parallel"] == 0


def test_an_offline_worker_reports_nothing_loaded(monkeypatch):
    """A worker that disconnected keeps no resident model: counting its last
    known lanes made an offline node's slots look free."""
    provider = _provider(monkeypatch, [{**_lane("m", 2), "loaded_models": [{"name": "m"}]}])
    provider.refresh_data()
    assert provider.get_debug_state()[1]["loaded"] is True

    provider._runtime_registry = _OfflineRegistry()

    state = provider.get_debug_state()[1]
    assert state["loaded"] is False
    assert state["lane_parallel"] == 0


def test_an_unreachable_worker_forgets_its_loaded_models(monkeypatch):
    provider = _provider(monkeypatch, [{**_lane("m", 2), "loaded_models": [{"name": "m"}]}])
    provider.refresh_data()
    assert "m" in provider._loaded_models

    provider._runtime_registry = _OfflineRegistry()
    monkeypatch.setattr(type(provider), "_fetch_ps_data", lambda self: None)
    provider._last_refresh = 0

    provider.refresh_data()

    assert provider._loaded_models == {}


def test_reserved_engine_gpu_never_exposes_capacity_for_additional_lanes(monkeypatch):
    _, provider = _facade_and_provider(monkeypatch, [])
    monkeypatch.setattr(
        provider._runtime_registry,
        "peek_runtime_snapshot",
        lambda _: {"runtime": {"reserved_engine_lane_id": "engine", "devices": {"mode": "none"}}},
    )
    capacity = provider.get_capacity_info()
    assert capacity.available_vram_mb == capacity.total_vram_mb == 0
    assert capacity.reserved_engine_lane_id == "engine"
