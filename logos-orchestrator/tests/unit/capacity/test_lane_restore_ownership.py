"""One owner recovers a lane a calibration journaled, and an unload that never goes out leaves no mark."""

import asyncio
import threading

from tests.unit.capacity.test_worker_lock_and_restore import (
    EMBED,
    EMBED_LANE,
    LANE,
    MODEL,
    PROVIDER,
    _entry,
    _planner,
    _Registry,
    _restore,
    _runtime_lane,
    _Table,
)

from logos.benchmarks.lane_restore_service import LaneRestoreService
from logos.capacity.lane_restore import UNLOADING, WORKER_LOCK_ID


class _Owner:
    """A journal that owns the given lanes."""

    def __init__(self, *lane_ids, forget=None):
        self.lane_ids = set(lane_ids)
        self._forget = forget

    def owns(self, provider_id, lane_id):
        return lane_id in self.lane_ids

    def forget(self, provider_id, lane_id=None):
        if self._forget:
            self._forget()

    def reserved_gpus(self):
        return {}


def _worker_lock_planner(owner):
    record = {LANE: _entry(LANE, MODEL, "0", False), EMBED_LANE: _entry(EMBED_LANE, EMBED, "0", True)}
    table = _Table([(PROVIDER, WORKER_LOCK_ID, True, 9, record)])
    planner = _planner(_Registry([]), table)
    planner.lane_restore = owner
    return planner, table


def test_the_planner_does_not_load_a_lane_the_journal_owns():
    planner, _ = _worker_lock_planner(_Owner(EMBED_LANE))

    assert [a.lane_id for a in _restore(planner)] == []  # the awake lane waits for the owned sleeper


def test_an_owned_sleeper_in_cooldown_still_holds_back_an_awake_lane_on_its_gpus(monkeypatch):
    planner, _ = _worker_lock_planner(_Owner(EMBED_LANE))
    monkeypatch.setattr(planner, "_lane_is_in_load_failure_cooldown", lambda _provider, lane_id: lane_id == EMBED_LANE)

    assert [a.lane_id for a in _restore(planner)] == []


def test_a_sleeper_the_planner_owns_still_yields_to_the_cooldown_rule(monkeypatch):
    planner, _ = _worker_lock_planner(_Owner())
    monkeypatch.setattr(planner, "_lane_is_in_load_failure_cooldown", lambda _provider, lane_id: lane_id == EMBED_LANE)

    assert [a.lane_id for a in _restore(planner)] == [LANE]


def test_a_cancelled_unload_clears_its_mark_after_the_journal_cleanup_ends():
    started, release = threading.Event(), threading.Event()
    record = {LANE: _entry(LANE, MODEL, "0", False)}
    table = _Table([(PROVIDER, WORKER_LOCK_ID, True, 9, record)])
    planner = _planner(_Registry([_runtime_lane(LANE, MODEL, "0")]), table)
    planner.lane_restore = _Owner(LANE, forget=lambda: (started.set(), release.wait(5)))

    async def scenario():
        task = asyncio.ensure_future(planner.forget_restored_lane(PROVIDER, LANE))
        while not started.is_set():
            await asyncio.sleep(0.01)
        task.cancel()
        release.set()
        try:
            await task
        except asyncio.CancelledError:
            pass

    asyncio.run(scenario())

    assert UNLOADING not in (table.rows[(PROVIDER, WORKER_LOCK_ID)][4] or {}).get(LANE, {})


def test_a_failed_journal_cleanup_clears_the_mark_of_the_unload_that_did_not_go_out():
    def boom():
        raise RuntimeError("database down")

    table = _Table([(PROVIDER, WORKER_LOCK_ID, True, 9, {LANE: _entry(LANE, MODEL, "0", False)})])
    planner = _planner(_Registry([_runtime_lane(LANE, MODEL, "0")]), table)
    planner.lane_restore = _Owner(LANE, forget=boom)

    try:
        asyncio.run(planner.forget_restored_lane(PROVIDER, LANE))
    except RuntimeError:
        pass

    assert UNLOADING not in (table.rows[(PROVIDER, WORKER_LOCK_ID)][4] or {}).get(LANE, {})


def _service_with_gpus(env_overrides):
    registry = _Registry([])
    registry.peek_runtime_snapshot = lambda pid: {
        "runtime": {"devices": {"devices": [{"extra": {"index": 0}}, {"extra": {"index": 1}}]}}
    }
    return LaneRestoreService(registry, planner=None)


def test_a_cuda_override_makes_the_footprint_every_gpu_of_the_worker():
    service = _service_with_gpus({})
    plain = {"gpu_devices": "0", "vllm_config": {}}
    remapped = {"gpu_devices": "0", "vllm_config": {"env_overrides": {"CUDA_VISIBLE_DEVICES": "1"}}}
    reordered = {"gpu_devices": "0", "vllm_config": {"env_overrides": {"CUDA_DEVICE_ORDER": "FASTEST_FIRST"}}}

    assert service._gpus(PROVIDER, plain) == {0}
    assert service._gpus(PROVIDER, remapped) == {0, 1}
    assert service._gpus(PROVIDER, reordered) == {0, 1}
