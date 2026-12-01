"""Dismissing a lane of a calibration, with the planner's restore records."""

import asyncio

import pytest
from tests.unit.benchmarks.test_lane_restore_service import _Journal
from tests.unit.capacity.test_worker_lock_and_restore import (
    LANE,
    MODEL,
    PROVIDER,
    _planner,
    _Registry,
    _restore,
    _runtime_lane,
    _Table,
)

from logos.benchmarks.lane_restore_service import LaneRestoreService
from logos.capacity.capacity_planner import RestoreRecordError
from logos.capacity.lane_restore import UNLOADING


class _Env:
    """A locked lane the planner records and a journal for it, stopped."""

    def __init__(self, monkeypatch):
        self.journal = _Journal(monkeypatch)
        self.registry = _Registry([_runtime_lane(LANE, MODEL, "0,1")])
        self.table = _Table([(PROVIDER, LANE, True, 5, None)])
        self.planner = _planner(self.registry, self.table)
        self.service = LaneRestoreService(self.registry, self.planner)
        self.planner.lane_restore = self.service
        _restore(self.planner)  # the lock records the running lane
        self.service.journal_lanes(PROVIDER)
        self.registry.lanes = []  # the calibration stopped it

    def record(self):
        return self.table.rows[(PROVIDER, LANE)][4]


@pytest.fixture
def env(monkeypatch):
    return _Env(monkeypatch)


def test_dismissing_a_missing_locked_lane_blocks_the_planner_and_deletes_the_journal_once(env):
    assert asyncio.run(env.service.dismiss(PROVIDER, LANE)) == 1

    assert UNLOADING in env.record()[LANE]
    assert env.journal.rows == {}
    assert env.service.reserved_gpus() == {}


def test_a_record_write_that_fails_leaves_journal_and_reservation_alone(env):
    env.planner._lane_restore_writer = lambda changes: False

    with pytest.raises(RestoreRecordError):
        asyncio.run(env.service.dismiss(PROVIDER, LANE))

    assert (PROVIDER, LANE) in env.journal.rows
    assert env.service.reserved_gpus() == {PROVIDER: {0, 1}}
    assert (PROVIDER, LANE) not in env.service._dismissed


def test_an_operator_unload_drops_the_journal_entry_after_the_record_is_written(env):
    asyncio.run(env.planner.forget_restored_lane(PROVIDER, LANE))

    assert UNLOADING in env.record()[LANE]
    assert env.journal.rows == {}


def test_an_unload_whose_record_write_fails_keeps_the_journal_entry(env):
    env.planner._lane_restore_writer = lambda changes: False

    with pytest.raises(RestoreRecordError):
        asyncio.run(env.planner.forget_restored_lane(PROVIDER, LANE))

    assert (PROVIDER, LANE) in env.journal.rows


def test_a_dismissal_the_planner_cannot_record_does_not_hide_the_lane_from_the_status(env):
    env.planner._lane_restore_writer = lambda changes: False
    with pytest.raises(RestoreRecordError):
        asyncio.run(env.service.dismiss(PROVIDER, LANE))

    (entry,) = asyncio.run(env.service.status())

    assert entry["lane_id"] == LANE and entry["locked"] is True
