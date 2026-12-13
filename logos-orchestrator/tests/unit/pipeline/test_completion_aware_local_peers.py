"""Synthetic routing replay with unequal cache sizes and service times."""

import json
import random
from collections import Counter
from dataclasses import replace
from unittest.mock import Mock

import pytest
from tests.unit.pipeline.test_correcting_scheduler import MockLogosNodeFacade, _make_scheduler, _make_view

from logos.pipeline.latency_store import LatencyStore
from logos.pipeline.scheduler_interface import SchedulingRequest

LARGE_CACHE_PEER, COMPACT_PEER, FAST_PEER = 701, 702, 703
MODEL = 800
# Provider ID, ready lanes, full-context slots per lane and observed service time.
PEERS = (
    (LARGE_CACHE_PEER, 2, 24, 32.0),
    (COMPACT_PEER, 1, 2, 20.0),
    (FAST_PEER, 2, 2, 18.0),
)


def replay_fixture(*peers):
    nodes = MockLogosNodeFacade()
    deployments = []
    for pid, lanes, full_context, service in peers:
        view = _make_view(model_id=MODEL, provider_id=pid)
        view.aggregate_active_requests = 0
        view.warmest_e2e_latency_p50_seconds = service
        view.lanes = [
            replace(
                view.lanes[0],
                lane_id=f"{pid}-{i}",
                active_requests=0,
                requests_running=0,
                num_parallel=full_context,
                e2e_latency_p50_seconds=service,
            )
            for i in range(lanes)
        ]
        nodes.set_view(MODEL, pid, view)
        deployments.append({"model_id": MODEL, "provider_id": pid, "type": "logosnode"})
    return nodes, _make_scheduler(logosnode=nodes), deployments


async def submit(scheduler, deployments, request_id, *, stream=False, **options):
    result = await scheduler.schedule(
        SchedulingRequest(
            request_id=request_id,
            payload={"model": "example", "messages": [{"role": "user", "content": "one two three"}], "stream": stream},
            classified_models=[(MODEL, 1.0, 5)],
            deployments=deployments,
            **options,
        )
    )
    assert result is not None and not result.was_queued
    return result


async def test_bursts_spread_without_a_fixed_worker_share(monkeypatch):
    rng = random.Random(314)
    monkeypatch.setattr(random, "random", random.Random(42).random)
    peers = list(PEERS)
    for iteration in range(8):
        rng.shuffle(peers)
        nodes, scheduler, deployments = replay_fixture(*peers)
        nodes.set_gpu_performance_score(LARGE_CACHE_PEER, 200)
        assigned = []
        in_flight = []
        for i in range(20):
            # All arrivals and completions occur between two worker status updates.
            if i > 6 and rng.random() < 0.45:
                nodes.on_request_complete(in_flight.pop(rng.randrange(len(in_flight))))
            request_id = f"{iteration}-{i}"
            result = await submit(scheduler, deployments, request_id)
            in_flight.append(request_id)
            assigned.append(result.provider_id)
        assert set(assigned[:5]) == {LARGE_CACHE_PEER, COMPACT_PEER, FAST_PEER}
        assert Counter(assigned)[FAST_PEER] > Counter(assigned)[LARGE_CACHE_PEER]


@pytest.mark.parametrize("stream", [False, True])
async def test_comparable_forecasts_respect_gpu_weights(monkeypatch, stream):
    monkeypatch.setattr(random, "random", random.Random(42).random)
    nodes, scheduler, deployments = replay_fixture((COMPACT_PEER, 1, 2, 20), (FAST_PEER, 1, 2, 20))
    nodes.set_gpu_performance_score(FAST_PEER, 300)
    counts = Counter()
    for index in range(200):
        request_id = f"tie-{index}"
        result = await submit(scheduler, deployments, request_id, stream=stream)
        counts[result.provider_id] += 1
        nodes.on_request_complete(request_id)
    assert 0.65 < counts[FAST_PEER] / 200 < 0.85


async def test_required_provider_stays_pinned_despite_a_faster_peer():
    _, scheduler, deployments = replay_fixture(*PEERS)
    result = await submit(scheduler, deployments, "pinned", required_provider_id=LARGE_CACHE_PEER)
    assert result.provider_id == LARGE_CACHE_PEER


@pytest.mark.parametrize("reservations_at_report", [1, 4])
async def test_outstanding_booking_consumes_reported_idle_sibling(reservations_at_report):
    nodes, scheduler, deployments = replay_fixture((LARGE_CACHE_PEER, 2, 24, 20), (COMPACT_PEER, 1, 2, 20))
    # The worker can report requests outside this orchestrator's ledger.
    for pid, reservations, running in ((LARGE_CACHE_PEER, reservations_at_report, 4), (COMPACT_PEER, 1, 1)):
        for i in range(reservations):
            nodes.try_reserve_capacity(MODEL, pid, f"existing-{pid}-{i}")
        view = nodes.get_model_scheduler_view(MODEL, pid)
        view.aggregate_active_requests = running
        view.lanes[0] = replace(view.lanes[0], active_requests=running, requests_running=running)
        nodes.set_view(MODEL, pid, view)

    first = await submit(scheduler, deployments, "seen-idle-sibling")
    assert first.provider_id == LARGE_CACHE_PEER
    second = await submit(scheduler, deployments, "stale-idle-sibling")
    assert second.provider_id == COMPACT_PEER
    large = next(row for row in second.routing_candidates if row["provider_id"] == LARGE_CACHE_PEER)
    assert large["peer_active_requests"] == 5
    assert large["peer_has_idle_lane"] is False


async def test_refused_reservation_falls_through_in_completion_order(monkeypatch):
    nodes, scheduler, deployments = replay_fixture(*PEERS)
    for i in range(8):
        nodes.try_reserve_capacity(MODEL, LARGE_CACHE_PEER, f"large-{i}")
    nodes.set_reserve(MODEL, FAST_PEER, False)
    reserve = Mock(wraps=nodes.try_reserve_capacity)
    monkeypatch.setattr(nodes, "try_reserve_capacity", reserve)
    result = await submit(scheduler, deployments, "refusal")
    assert result.provider_id == COMPACT_PEER
    assert [call.args[1] for call in reserve.call_args_list] == [FAST_PEER, COMPACT_PEER]
    assert [row["provider_id"] for row in result.routing_candidates] == [FAST_PEER, COMPACT_PEER, LARGE_CACHE_PEER]


@pytest.mark.parametrize("observed_service", [20, None])
async def test_newly_loaded_peer_can_relieve_busy_peer_without_service_history(monkeypatch, observed_service):
    monkeypatch.setattr(random, "random", lambda: 0.0)
    nodes, scheduler, deployments = replay_fixture(
        (LARGE_CACHE_PEER, 1, 24, observed_service), (COMPACT_PEER, 1, 2, None)
    )
    for i in range(6):
        nodes.try_reserve_capacity(MODEL, LARGE_CACHE_PEER, f"busy-{i}")
    result = await submit(scheduler, deployments, "new-peer")
    assert result.provider_id == COMPACT_PEER


@pytest.mark.parametrize("stream, expected", [(False, FAST_PEER), (True, COMPACT_PEER)])
async def test_busy_fast_peer_finishes_first_while_idle_slow_peer_streams_first(stream, expected):
    nodes, scheduler, deployments = replay_fixture((FAST_PEER, 1, 24, 5), (COMPACT_PEER, 1, 2, 120))
    fast = nodes.get_model_scheduler_view(MODEL, FAST_PEER)
    fast.aggregate_active_requests = 2
    fast.aggregate_queue_waiting = 1
    fast.lanes[0] = replace(fast.lanes[0], active_requests=2, requests_running=1, queue_waiting=1)
    nodes.set_view(MODEL, FAST_PEER, fast)
    result = await submit(scheduler, deployments, "busy-fast", stream=stream)
    assert result.provider_id == expected


@pytest.mark.parametrize("queue_depth, selected", [(0, FAST_PEER), (3, COMPACT_PEER)])
async def test_worker_end_to_end_time_includes_first_token_latency_but_follows_orchestrator_queue(
    queue_depth, selected
):
    nodes, scheduler, deployments = replay_fixture((FAST_PEER, 1, 4, 120), (COMPACT_PEER, 1, 24, 25))
    store = LatencyStore()
    scheduler._latency_store = store
    model = nodes.get_model_name(MODEL, FAST_PEER)
    store.record_ttft(model, FAST_PEER, 8)
    store.record_e2e_latency(model, FAST_PEER, 20)
    for i in range(queue_depth):
        scheduler._queue_mgr.enqueue(f"queued-{i}", MODEL)
    result = await submit(scheduler, deployments, "measured-completion")
    assert result.provider_id == selected
    row = next(row for row in result.routing_candidates if row["provider_id"] == FAST_PEER)
    queue_wait = (queue_depth / 4) * 20
    assert row["queue_depth"] == queue_depth
    assert row["expected_wait_s"] == queue_wait + 8
    assert row["expected_finish_s"] == queue_wait + 20


async def test_completion_forecast_uses_only_routable_lane_latency_and_concurrency():
    nodes, scheduler, deployments = replay_fixture((LARGE_CACHE_PEER, 1, 4, 20), (FAST_PEER, 1, 4, 5))
    view = nodes.get_model_scheduler_view(MODEL, LARGE_CACHE_PEER)
    view.lanes.append(
        replace(view.lanes[0], lane_id="sleeping", sleep_state="sleeping", e2e_latency_p50_seconds=1, num_parallel=24)
    )
    view.warmest_e2e_latency_p50_seconds = 1
    nodes.set_view(MODEL, LARGE_CACHE_PEER, view)
    for i in range(4):
        scheduler._queue_mgr.enqueue(f"queued-{i}", MODEL)

    result = await submit(scheduler, deployments, "eligible-lanes")
    assert result.provider_id == FAST_PEER
    forecasts = {row["provider_id"]: row["expected_finish_s"] for row in result.routing_candidates}
    assert forecasts == {FAST_PEER: 10, LARGE_CACHE_PEER: 40}


async def test_completion_order_stops_at_cold_peer_and_preserves_weighted_fallthrough(monkeypatch, tmp_path):
    monkeypatch.setattr(random, "random", lambda: 0.99)
    decision_log = tmp_path / "decisions.jsonl"
    monkeypatch.setenv("ECCS_DECISION_LOG", str(decision_log))
    nodes, scheduler, deployments = replay_fixture(
        (LARGE_CACHE_PEER, 1, 24, 250), (COMPACT_PEER, 1, 2, 180), (FAST_PEER, 1, 1, 5)
    )
    fast = nodes.get_model_scheduler_view(MODEL, FAST_PEER)
    # Its time to first token is 50s, after either of the 45s cold starts.
    fast.aggregate_queue_waiting = 10
    fast.lanes[0] = replace(fast.lanes[0], queue_waiting=10)
    nodes.set_view(MODEL, FAST_PEER, fast)
    for pid in (704, 705):
        nodes.set_view(MODEL, pid, _make_view(model_id=MODEL, provider_id=pid, best_lane_state="cold", is_loaded=False))
        deployments.append({"model_id": MODEL, "provider_id": pid, "type": "logosnode"})

    result = await submit(scheduler, deployments, "cold-boundary")
    assert result.provider_id == COMPACT_PEER
    expected = [COMPACT_PEER, LARGE_CACHE_PEER, 705, 704, FAST_PEER]
    assert [entry["provider_id"] for entry in result.routing_candidates] == expected
    decision = json.loads(decision_log.read_text())
    assert [entry["provider_id"] for entry in decision["candidates"]] == expected
    assert decision["selected_provider_id"] == expected[0]
    assert result.routing_candidates[0]["expected_finish_s"] < result.routing_candidates[1]["expected_finish_s"]
