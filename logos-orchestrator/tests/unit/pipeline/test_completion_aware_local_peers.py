"""Synthetic routing replay with unequal cache sizes and service times."""

import random
from collections import Counter
from dataclasses import replace

import pytest
from tests.unit.pipeline.test_correcting_scheduler import MockLogosNodeFacade, _make_scheduler, _make_view

from logos.pipeline.scheduler_interface import SchedulingRequest

LARGE_CACHE_PEER, COMPACT_PEER, FAST_PEER = 701, 702, 703
MODEL = 800


class ReplayNodes(MockLogosNodeFacade):
    def __init__(self):
        super().__init__()
        self.active = Counter()
        self.reserve_calls = []

    def get_active_count(self, _model_id, provider_id):
        return self.active[provider_id]

    def try_reserve_capacity(self, model_id, provider_id, request_id):
        self.reserve_calls.append(provider_id)
        if not super().try_reserve_capacity(model_id, provider_id, request_id):
            return False
        self.active[provider_id] += 1
        return True


def replay_fixture(order=(LARGE_CACHE_PEER, COMPACT_PEER, FAST_PEER), *, comparable=False):
    nodes = ReplayNodes()
    # Deliberately hold the worker telemetry at the initial idle observation:
    # a burst can arrive entirely between two status updates.
    fixtures = (
        (LARGE_CACHE_PEER, 2, 24, 32.0),
        (COMPACT_PEER, 1, 2, 20.0),
        (FAST_PEER, 2, 2, 18.0),
    )
    for pid, lanes, full_context, service in fixtures:
        view = _make_view(model_id=MODEL, provider_id=pid)
        lane = view.lanes[0]
        view.aggregate_active_requests = 0
        view.warmest_e2e_latency_p50_seconds = 20 if comparable else service
        view.lanes = [
            replace(lane, lane_id=f"{pid}-{i}", active_requests=0, requests_running=0, num_parallel=full_context)
            for i in range(lanes)
        ]
        nodes.set_view(MODEL, pid, view)
    nodes.set_gpu_performance_score(LARGE_CACHE_PEER, 200)
    deployments = [{"model_id": MODEL, "provider_id": p, "type": "logosnode"} for p in order]
    return nodes, _make_scheduler(logosnode=nodes), deployments


async def choose(scheduler, deployments, request_id, **options):
    result = await scheduler.schedule(
        SchedulingRequest(
            request_id=request_id,
            payload={"model": "example", "messages": [{"role": "user", "content": "one two three"}]},
            classified_models=[(MODEL, 1.0, 5)],
            deployments=deployments,
            **options,
        )
    )
    assert result is not None and not result.was_queued
    return result.provider_id


@pytest.mark.asyncio
async def test_bursts_spread_without_a_fixed_worker_share():
    rng = random.Random(314)
    providers = [LARGE_CACHE_PEER, COMPACT_PEER, FAST_PEER]
    for iteration in range(8):
        rng.shuffle(providers)
        nodes, scheduler, deployments = replay_fixture(providers)
        assigned = []
        for i in range(20):
            # Occasionally finish one request between submissions; tie outcomes
            # and the traffic mix need not be identical from wave to wave.
            if i > 6 and rng.random() < 0.45:
                nodes.active[rng.choice([p for p in providers if nodes.active[p] > 0])] -= 1
            assigned.append(await choose(scheduler, deployments, f"{iteration}-{i}"))
        assert set(assigned[:5]) == set(providers)  # warm idle nodes take work in the first wave
        counts = Counter(assigned)
        assert len(counts) == 3
        assert counts[FAST_PEER] > counts[LARGE_CACHE_PEER]  # more completions where the learned service time is lower
        assert counts[LARGE_CACHE_PEER] > 0  # a slower worker still contributes when it has slack


@pytest.mark.asyncio
async def test_equal_completion_forecasts_rotate_and_affinity_stays_pinned():
    nodes, scheduler, deployments = replay_fixture(comparable=True)
    seeds = []
    for i in range(9):
        nodes.active.clear()  # every request finishes before the next
        seeds.append(await choose(scheduler, deployments, f"tie-{i}"))
    assert all(len(set(seeds[i : i + 3])) == 3 for i in (0, 3, 6))

    assert await choose(scheduler, deployments, "pinned", required_provider_id=LARGE_CACHE_PEER) == LARGE_CACHE_PEER


@pytest.mark.asyncio
async def test_busy_node_with_free_kv_is_not_preferred_over_idle_peers_and_admission_still_wins():
    nodes, scheduler, deployments = replay_fixture()
    nodes.active[LARGE_CACHE_PEER] = 8  # well below its KV-backed limit
    # A gap outside the near-tie band exercises fallback from the faster peer.
    nodes.get_model_scheduler_view(MODEL, COMPACT_PEER).warmest_e2e_latency_p50_seconds = 24
    nodes.set_reserve(MODEL, FAST_PEER, False)  # expected fastest idle candidate cannot admit
    assert await choose(scheduler, deployments, "refusal") == COMPACT_PEER
    assert nodes.reserve_calls[:2] == [FAST_PEER, COMPACT_PEER]


@pytest.mark.asyncio
async def test_idle_sibling_survives_uneven_occupancy_but_unreported_reservation_can_fill_it():
    nodes, scheduler, deployments = replay_fixture((LARGE_CACHE_PEER, COMPACT_PEER), comparable=True)
    large_peer = nodes.get_model_scheduler_view(MODEL, LARGE_CACHE_PEER)
    compact_peer = nodes.get_model_scheduler_view(MODEL, COMPACT_PEER)
    large_peer.lanes[0] = replace(large_peer.lanes[0], active_requests=4, requests_running=4)
    large_peer.aggregate_active_requests = 4
    compact_peer.lanes[0] = replace(compact_peer.lanes[0], active_requests=1, requests_running=1)
    compact_peer.aggregate_active_requests = 1
    nodes.active.update({LARGE_CACHE_PEER: 4, COMPACT_PEER: 1})
    # It is worth using the idle sibling instead of co-scheduling on the compact peer.
    assert await choose(scheduler, deployments, "has-idle-sibling") == LARGE_CACHE_PEER
    # The booking now fills that idle lane, even though telemetry is identical.
    assert await choose(scheduler, deployments, "booking-fills-sibling") == COMPACT_PEER
