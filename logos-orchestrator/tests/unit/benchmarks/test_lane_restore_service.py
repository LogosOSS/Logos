"""Lanes a calibration stops come back; one that does not is reported."""

import asyncio
from datetime import UTC, datetime
from unittest.mock import AsyncMock

import pytest

from logos.benchmarks import lane_displacements as journal
from logos.benchmarks import lane_restore_service as module
from logos.benchmarks.lane_restore_service import LaneRestoreService
from logos.benchmarks.reservations import benchmark_reservations

PROVIDER = 7
LANE = "planner-Mellum"
MODEL = "JetBrains/Mellum"
CONFIG = {"lane_id": LANE, "model": MODEL, "vllm": True, "gpu_devices": "0,1"}


def _lane(lane_id=LANE, state="running", transition=None, gpus="0,1", sleeping=False):
    return {
        "lane_id": lane_id,
        "model": MODEL,
        "runtime_state": "sleeping" if sleeping else state,
        "sleep_state": "sleeping" if sleeping else "awake",
        "transition": transition,
        "lane_config": {**CONFIG, "lane_id": lane_id, "gpu_devices": gpus},
    }


class _Journal:
    """The journal table in memory, behind the functions the service calls."""

    def __init__(self, monkeypatch):
        self.rows = {}
        monkeypatch.setattr(journal, "record", self.record)
        monkeypatch.setattr(journal, "rows", self.read)
        monkeypatch.setattr(journal, "get", self.get)
        monkeypatch.setattr(journal, "mark_restored", self.mark_restored)
        monkeypatch.setattr(journal, "forget", self.forget)
        monkeypatch.setattr(journal, "mark_failed", self.mark_failed)
        monkeypatch.setattr(journal, "mark_notified", self.mark_notified)
        monkeypatch.setattr(journal, "retry", self.retry)
        monkeypatch.setattr(module.nightly_store, "calibration_claims", lambda: [])

    def record(self, provider_id, lanes, reason):
        for lane_id, entry in lanes.items():
            self.rows.setdefault(
                (provider_id, lane_id),
                {
                    "provider_id": provider_id,
                    "provider_name": "deioma",
                    "lane_id": lane_id,
                    "model_name": entry["lane_config"]["model"],
                    "lane_config": entry["lane_config"],
                    "sleeping": bool(entry.get("sleeping")),
                    "reason": reason,
                    "status": "pending",
                    "attempts": 0,
                    "last_error": None,
                    "next_attempt_at": None,
                    "notified_at": None,
                    "restored": False,
                    "displaced_at": datetime(2026, 11, 29, 4, tzinfo=UTC),
                    "age_s": 60,
                    "due": True,
                },
            )

    def read(self, provider_id=None):
        return [dict(r) for k, r in self.rows.items() if provider_id in (None, k[0])]

    def get(self, provider_id, lane_id):
        row = self.rows.get((provider_id, lane_id))
        return dict(row) if row else None

    def mark_restored(self, provider_id, lane_id):
        self.rows[(provider_id, lane_id)]["restored"] = True

    def forget(self, provider_id, lane_id=None):
        keys = [k for k in self.rows if k[0] == provider_id and lane_id in (None, k[1])]
        for key in keys:
            del self.rows[key]
        return len(keys)

    def mark_failed(self, provider_id, lane_id, error, delay_s, *, gave_up):
        row = self.rows[(provider_id, lane_id)]
        row.update(attempts=row["attempts"] + 1, last_error=error, status="failed" if gave_up else "pending")
        row["due"] = False

    def mark_notified(self, provider_id, lane_id):
        row = self.rows.get((provider_id, lane_id))  # an UPDATE of a deleted row changes nothing
        if row is not None:
            row["notified_at"] = datetime.now(UTC)

    def retry(self, provider_id, lane_id):
        row = self.rows.get((provider_id, lane_id))
        if row is None:
            return False
        row.update(status="pending", attempts=0, notified_at=None, due=True)
        return True


class _Registry:
    def __init__(self, lanes):
        self.lanes = lanes
        self.calibrating = False

    def peek_runtime_snapshot(self, provider_id):  # noqa: ARG002
        return {"runtime": {"lanes": list(self.lanes), "devices": {"devices": []}}}

    def is_provider_online(self, provider_id):  # noqa: ARG002
        return True

    def has_received_first_status(self, provider_id):  # noqa: ARG002
        return True

    def is_calibrating(self, provider_id):  # noqa: ARG002
        return self.calibrating

    def is_cordoned(self, provider_id):  # noqa: ARG002
        return False


class _Facade:
    def get_provider_name(self, provider_id):  # noqa: ARG002
        return "deioma"


class _Planner:
    _facade = _Facade()

    def __init__(self, locked=None):
        # None: every lane is locked, as a worker lock would make it.
        self.locked = locked if locked is None else set(locked)
        self.forgotten = []

    async def forget_restored_lane(self, provider_id, lane_id, *, drop_journal=True):  # noqa: ARG002
        self.forgotten.append((provider_id, lane_id))

    def is_lane_locked(self, provider_id, lane_id):  # noqa: ARG002
        return self.locked is None or lane_id in self.locked

    def is_worker_locked(self, provider_id):  # noqa: ARG002
        return False


@pytest.fixture
def table(monkeypatch):
    return _Journal(monkeypatch)


def _service(lanes, planner=None, notify=None, resolve=None):
    return LaneRestoreService(
        _Registry(lanes),
        planner or _Planner(),
        notify=notify or AsyncMock(return_value=True),
        resolve=resolve or AsyncMock(return_value=True),
    )


def _pass(service):
    """One 15 s tick: due lanes are tried, and the tasks run to their end."""

    async def run():
        await service.kick()
        await asyncio.gather(*service._tasks.values())

    asyncio.run(run())


def _journal_and_restore(service, table, *, restorer):  # noqa: ARG001
    service.journal_lanes(PROVIDER)
    assert len(table.rows) == 1
    service.registry.lanes = []  # the calibration stopped the lane
    _pass(service)


class _Restorer:
    def __init__(self, fail=0, sleep_fail=0, gate=None):
        self.fail, self.sleep_fail, self.gate = fail, sleep_fail, gate
        self.added, self.slept, self.removed = [], [], []
        self.hook = lambda: None
        self.remove_gate = None
        self.waiting = None  # an Event the test waits on: a load is held at the gate

    def bound(self, options):
        """What the service builds: the hook runs right before each command."""
        self.hook = options.get("before_dispatch") or (lambda: None)
        return self

    async def add_lane(self, provider_id, config):  # noqa: ARG002
        self.hook()
        if self.gate is not None:
            if self.waiting is not None:
                self.waiting.set()
            await self.gate.wait()
        if self.fail:
            self.fail -= 1
            raise RuntimeError("not enough VRAM")
        self.added.append(config["lane_id"])

    async def sleep_lane(self, provider_id, config):  # noqa: ARG002
        self.hook()
        if self.sleep_fail:
            self.sleep_fail -= 1
            raise RuntimeError("sleep refused")
        self.slept.append(config["lane_id"])

    async def remove_lane(self, provider_id, lane_id):  # noqa: ARG002
        self.hook()
        if self.remove_gate is not None:
            if self.waiting is not None:
                self.waiting.set()
            await self.remove_gate.wait()
        self.removed.append(lane_id)


def _use(monkeypatch, restorer):
    monkeypatch.setattr(module, "LaneRestorer", lambda registry, **options: restorer.bound(options))


def test_a_stopped_lane_is_loaded_again_and_leaves_the_journal(table, monkeypatch):
    restorer = _Restorer()
    _use(monkeypatch, restorer)
    _journal_and_restore(_service([_lane()]), table, restorer=restorer)
    assert restorer.added == [LANE]
    assert table.rows == {}


def test_a_lane_that_slept_is_put_to_sleep_again(table, monkeypatch):
    restorer = _Restorer()
    _use(monkeypatch, restorer)
    sleeping = {**_lane(state="sleeping"), "sleep_state": "sleeping"}
    _journal_and_restore(_service([sleeping]), table, restorer=restorer)
    assert (restorer.added, restorer.slept) == ([LANE], [LANE])


def test_a_lane_the_run_left_alone_is_only_dropped_from_the_journal(table, monkeypatch):
    restorer = _Restorer()
    _use(monkeypatch, restorer)
    service = _service([_lane()])
    service.journal_lanes(PROVIDER)
    _pass(service)
    assert restorer.added == [] and table.rows == {}


def test_nothing_is_restored_while_the_worker_calibrates(table, monkeypatch):
    restorer = _Restorer()
    _use(monkeypatch, restorer)
    service = _service([_lane()])
    service.journal_lanes(PROVIDER)
    service.registry.lanes = []
    service.registry.calibrating = True
    _pass(service)
    assert restorer.added == [] and len(table.rows) == 1


def test_a_locked_lane_is_never_given_up_and_reported_at_the_first_failure(table, monkeypatch):
    notify = AsyncMock(return_value=True)
    restorer = _Restorer(fail=5)
    _use(monkeypatch, restorer)
    service = _service([_lane()], planner=_Planner(locked={LANE}), notify=notify)
    service.journal_lanes(PROVIDER)
    assert service.reserved_gpus() == {PROVIDER: {0, 1}}
    service.registry.lanes = []
    for _ in range(6):
        table.rows[(PROVIDER, LANE)]["due"] = True
        _pass(service)
        if table.rows:
            assert table.rows[(PROVIDER, LANE)]["status"] == "pending"
    assert restorer.added == [LANE] and table.rows == {}
    assert notify.await_count == 1


def test_an_undelivered_notification_is_tried_again(table, monkeypatch):
    notify = AsyncMock(side_effect=[False, True])
    _use(monkeypatch, _Restorer(fail=99))
    service = _service([_lane()], planner=_Planner(locked={LANE}), notify=notify)
    service.journal_lanes(PROVIDER)
    service.registry.lanes = []
    for _ in range(3):
        table.rows[(PROVIDER, LANE)]["due"] = True
        _pass(service)
    assert notify.await_count == 2
    assert table.rows[(PROVIDER, LANE)]["notified_at"] is not None


def test_a_model_nightly_reserved_is_left_alone(table, monkeypatch):
    restorer = _Restorer()
    _use(monkeypatch, restorer)
    owner = -77
    benchmark_reservations.reserve_nightly(PROVIDER, MODEL, owner)
    try:
        _journal_and_restore(_service([_lane()]), table, restorer=restorer)
    finally:
        benchmark_reservations.release(owner)
    assert restorer.added == [] and len(table.rows) == 1


def test_an_operator_unload_and_dismiss_drop_the_entry(table):
    service = _service([_lane()], planner=_Planner(locked={LANE}))
    service.journal_lanes(PROVIDER)
    asyncio.run(service.forget(PROVIDER, LANE))
    assert table.rows == {} and service.reserved_gpus() == {}
    service.journal_lanes(PROVIDER)
    assert asyncio.run(service.dismiss(PROVIDER, LANE)) == 1
    assert asyncio.run(service.dismiss(PROVIDER, LANE)) == 0


def test_retry_makes_a_failed_lane_due_again(table):
    service = _service([_lane()])
    service.journal_lanes(PROVIDER)
    table.rows[(PROVIDER, LANE)].update(status="failed", attempts=3)
    assert asyncio.run(service.retry(PROVIDER, LANE)) is True
    assert table.rows[(PROVIDER, LANE)]["status"] == "pending"
    assert asyncio.run(service.retry(PROVIDER, "missing")) is False


def test_status_lists_what_the_panel_shows(table):
    service = _service([_lane()], planner=_Planner(locked={LANE}))
    service.journal_lanes(PROVIDER)
    (entry,) = asyncio.run(service.status())
    assert (entry["provider_name"], entry["lane_id"], entry["gpu_devices"]) == ("deioma", LANE, "0,1")
    assert (entry["locked"], entry["reason"], entry["status"]) == (True, "calibration", "pending")


def test_sleepers_are_restored_before_awake_lanes_that_share_their_gpus(table, monkeypatch):
    restorer = _Restorer()
    _use(monkeypatch, restorer)
    awake, sleeper = _lane("a-awake"), _lane("b-sleeper", sleeping=True)
    service = _service([awake, sleeper])
    service.journal_lanes(PROVIDER)
    service.registry.lanes = []

    _pass(service)

    assert restorer.added == ["b-sleeper", "a-awake"]
    assert restorer.slept == ["b-sleeper"]


def test_a_failed_sleep_is_tried_again_and_the_lane_is_not_dropped_awake(table, monkeypatch):
    restorer = _Restorer(sleep_fail=1)
    _use(monkeypatch, restorer)
    service = _service([_lane(sleeping=True)])
    service.journal_lanes(PROVIDER)
    service.registry.lanes = []

    _pass(service)  # the lane loads, its sleep fails
    assert restorer.added == [LANE] and restorer.slept == []
    assert table.rows[(PROVIDER, LANE)]["restored"] is True
    service.registry.lanes = [_lane()]  # loaded and awake

    table.rows[(PROVIDER, LANE)]["due"] = True
    _pass(service)

    assert restorer.slept == [LANE]
    assert restorer.added == [LANE]  # not loaded a second time
    assert table.rows == {}


def test_a_lane_that_was_never_stopped_and_slept_before_is_not_put_to_sleep(table, monkeypatch):
    restorer = _Restorer()
    _use(monkeypatch, restorer)
    service = _service([_lane(sleeping=True)])
    service.journal_lanes(PROVIDER)
    service.registry.lanes = [_lane()]  # woken by demand, never restored by us

    _pass(service)

    assert restorer.slept == [] and table.rows == {}


def test_a_lane_in_the_error_state_is_removed_and_loaded_again(table, monkeypatch):
    restorer = _Restorer()
    _use(monkeypatch, restorer)
    service = _service([_lane()])
    service.journal_lanes(PROVIDER)
    service.registry.lanes = [_lane(state="error")]

    _pass(service)

    assert restorer.removed == [LANE] and restorer.added == [LANE]
    assert table.rows == {}


def test_a_lane_that_is_starting_is_waited_for(table, monkeypatch):
    restorer = _Restorer()
    _use(monkeypatch, restorer)
    service = _service([_lane()])
    service.journal_lanes(PROVIDER)
    service.registry.lanes = [_lane(state="starting")]

    _pass(service)

    assert restorer.added == [] and len(table.rows) == 1


def test_a_dismissed_lane_is_not_loaded_by_a_pass_that_already_started(table, monkeypatch):
    gate = asyncio.Event
    restorer = _Restorer()
    _use(monkeypatch, restorer)
    first, second = _lane("a-lane", gpus="0"), _lane("b-lane", gpus="1")
    service = _service([first, second])
    service.journal_lanes(PROVIDER)
    service.registry.lanes = []

    async def run():
        restorer.gate, restorer.waiting = gate(), asyncio.Event()
        await service.kick()
        await restorer.waiting.wait()  # the pass is in the load of a-lane
        assert await service.dismiss(PROVIDER, "b-lane") == 1
        restorer.gate.set()
        await asyncio.gather(*service._tasks.values())

    asyncio.run(run())

    assert restorer.added == ["a-lane"]
    assert (PROVIDER, "b-lane") not in table.rows


def test_dismissing_a_missing_lane_also_clears_the_planner_restore_record(table):
    planner = _Planner(locked={LANE})
    service = _service([_lane()], planner=planner)
    service.journal_lanes(PROVIDER)
    service.registry.lanes = []

    assert asyncio.run(service.dismiss(PROVIDER, LANE)) == 1

    assert planner.forgotten == [(PROVIDER, LANE)]


def test_dismissing_a_lane_the_worker_runs_leaves_the_planner_alone(table):
    planner = _Planner(locked={LANE})
    service = _service([_lane()], planner=planner)
    service.journal_lanes(PROVIDER)

    assert asyncio.run(service.dismiss(PROVIDER, LANE)) == 1

    assert planner.forgotten == []


def test_a_restore_that_succeeds_does_not_touch_the_planner_records(table, monkeypatch):
    planner = _Planner(locked={LANE})
    _use(monkeypatch, _Restorer())
    service = _service([_lane()], planner=planner)
    service.journal_lanes(PROVIDER)
    service.registry.lanes = []

    _pass(service)

    assert table.rows == {} and planner.forgotten == []


def test_finishing_one_locked_lane_keeps_the_gpus_of_another_reserved(table, monkeypatch):
    _use(monkeypatch, _Restorer())
    lanes = [_lane("a-lane", gpus="0"), _lane("b-lane", gpus="1")]
    service = _service(lanes, planner=_Planner(locked={"a-lane", "b-lane"}))
    service.journal_lanes(PROVIDER)
    assert service.reserved_gpus() == {PROVIDER: {0, 1}}

    asyncio.run(service._complete(PROVIDER, "a-lane"))

    assert service.reserved_gpus() == {PROVIDER: {1}}


def test_a_dismissal_keeps_the_gpus_of_other_pending_lanes_reserved(table):
    lanes = [_lane("a-lane", gpus="0"), _lane("b-lane", gpus="1")]
    service = _service(lanes, planner=_Planner(locked={"a-lane", "b-lane"}))
    service.journal_lanes(PROVIDER)

    asyncio.run(service.dismiss(PROVIDER, "a-lane"))

    assert service.reserved_gpus() == {PROVIDER: {1}}


def test_the_backoff_of_a_locked_lane_survives_a_thousand_failures(table, monkeypatch):
    seen = []
    monkeypatch.setattr(journal, "mark_failed", lambda pid, lane, error, delay, *, gave_up: seen.append(delay))
    service = _service([_lane()], planner=_Planner(locked={LANE}))
    service.journal_lanes(PROVIDER)
    row = {**table.rows[(PROVIDER, LANE)], "attempts": 5000}

    asyncio.run(service._record_failure(PROVIDER, row, RuntimeError("no room")))

    assert seen == [module.MAX_LOCKED_DELAY_S]


def test_a_dismissal_while_the_notification_is_sent_stops_the_load(table, monkeypatch):
    restorer = _Restorer()
    _use(monkeypatch, restorer)
    release = asyncio.Event
    holder = {}

    async def slow_notify(*args, **kwargs):  # noqa: ARG001
        holder["entered"].set()
        await holder["event"].wait()
        return True

    service = _service([_lane()], planner=_Planner(locked={LANE}), notify=slow_notify)
    service.journal_lanes(PROVIDER)
    service.registry.lanes = []
    table.rows[(PROVIDER, LANE)].update(attempts=1)  # a notification is due

    async def run():
        holder["event"], holder["entered"] = release(), release()
        await service.kick()
        await holder["entered"].wait()  # the pass waits for the inbox
        assert await service.dismiss(PROVIDER, LANE) == 1
        holder["event"].set()
        await asyncio.gather(*service._tasks.values())

    asyncio.run(run())

    assert restorer.added == []
    assert table.rows == {}


def test_an_operator_unload_while_the_notification_is_sent_stops_the_load(table, monkeypatch):
    restorer = _Restorer()
    _use(monkeypatch, restorer)
    holder = {}

    async def slow_notify(*args, **kwargs):  # noqa: ARG001
        holder["entered"].set()
        await holder["event"].wait()
        return True

    service = _service([_lane()], planner=_Planner(locked={LANE}), notify=slow_notify)
    service.journal_lanes(PROVIDER)
    service.registry.lanes = []
    table.rows[(PROVIDER, LANE)].update(attempts=1)  # a notification is due

    async def run():
        holder["event"], holder["entered"] = asyncio.Event(), asyncio.Event()
        await service.kick()
        await holder["entered"].wait()
        await service.forget(PROVIDER, LANE)  # the planner's unload path
        holder["event"].set()
        await asyncio.gather(*service._tasks.values())

    asyncio.run(run())

    assert restorer.added == []
    assert table.rows == {}


def test_unloading_a_whole_worker_fences_every_journaled_lane(table):
    service = _service([_lane()])
    service.journal_lanes(PROVIDER)

    asyncio.run(service.forget(PROVIDER))

    assert (PROVIDER, LANE) in service._dismissed


def test_a_dismissal_is_forgotten_once_the_lane_is_journaled_again(table, monkeypatch):
    restorer = _Restorer()
    _use(monkeypatch, restorer)
    service = _service([_lane()])
    service.journal_lanes(PROVIDER)
    asyncio.run(service.dismiss(PROVIDER, LANE))
    service.journal_lanes(PROVIDER)
    service.registry.lanes = []

    _pass(service)

    assert restorer.added == [LANE]


def test_a_dismissal_that_fails_leaves_the_lane_to_be_restored(table, monkeypatch):
    restorer = _Restorer()
    _use(monkeypatch, restorer)
    planner = _Planner()

    async def refuse(provider_id, lane_id, *, drop_journal=True):  # noqa: ARG001
        raise RuntimeError("record write failed")

    planner.forget_restored_lane = refuse
    service = _service([_lane()], planner=planner)
    service.journal_lanes(PROVIDER)
    service.registry.lanes = []

    with pytest.raises(RuntimeError):
        asyncio.run(service.dismiss(PROVIDER, LANE))
    _pass(service)

    assert restorer.added == [LANE]


def test_the_sleep_is_owed_before_the_load_goes_out_and_survives_its_timeout(table, monkeypatch):
    events = []

    class Logging(_Restorer):
        async def add_lane(self, provider_id, config):
            events.append("load")
            await super().add_lane(provider_id, config)

    restorer = Logging(fail=1)  # the load answers with a failure (e.g. no fresh status)
    _use(monkeypatch, restorer)
    mark = table.mark_restored
    monkeypatch.setattr(journal, "mark_restored", lambda pid, lane: (events.append("owed"), mark(pid, lane)))
    service = _service([_lane(sleeping=True)])
    service.journal_lanes(PROVIDER)
    service.registry.lanes = []

    _pass(service)
    assert events == ["owed", "load"]
    assert table.rows[(PROVIDER, LANE)]["restored"] is True

    service.registry.lanes = [_lane()]  # the lane did load, awake
    table.rows[(PROVIDER, LANE)]["due"] = True
    _pass(service)

    assert restorer.slept == [LANE] and table.rows == {}


def test_a_lane_that_was_not_asleep_is_never_marked_as_owing_sleep(table, monkeypatch):
    _use(monkeypatch, _Restorer())
    marked = []
    monkeypatch.setattr(journal, "mark_restored", lambda pid, lane: marked.append((pid, lane)))
    service = _service([_lane()])
    service.journal_lanes(PROVIDER)
    service.registry.lanes = []

    _pass(service)

    assert marked == [] and table.rows == {}


def test_a_dismissal_between_two_commands_of_one_restore_stops_the_second(table, monkeypatch):
    restorer = _Restorer()
    _use(monkeypatch, restorer)
    service = _service([_lane()])
    service.journal_lanes(PROVIDER)
    service.registry.lanes = [_lane(state="error")]  # removed first, then loaded again

    async def run():
        restorer.remove_gate, restorer.waiting = asyncio.Event(), asyncio.Event()
        await service.kick()
        await restorer.waiting.wait()  # the removal is on its way
        assert await service.dismiss(PROVIDER, LANE) == 1
        restorer.remove_gate.set()
        await asyncio.gather(*service._tasks.values())

    asyncio.run(run())

    assert restorer.removed == [LANE]
    assert restorer.added == []
    assert table.rows == {}


def test_a_lane_waking_or_falling_asleep_is_journaled_in_its_target_state(table):
    service = _service(
        [
            _lane("waking", state="loaded", transition="waking", sleeping=True),
            _lane("dozing", state="running", transition="falling_asleep"),
            _lane("leaving", state="running", transition="stopping"),
        ]
    )

    assert service.journal_lanes(PROVIDER) == 2
    assert table.rows[(PROVIDER, "waking")]["sleeping"] is False
    assert table.rows[(PROVIDER, "dozing")]["sleeping"] is True
    assert (PROVIDER, "leaving") not in table.rows


def test_completion_dismissal_and_unload_resolve_the_failure_notification(table):
    resolve = AsyncMock(return_value=True)
    service = _service([_lane()], resolve=resolve)
    for finish in (
        lambda: service._complete(PROVIDER, LANE),
        lambda: service.dismiss(PROVIDER, LANE),
        lambda: service.forget(PROVIDER, LANE),
    ):
        service.journal_lanes(PROVIDER)
        table.rows[(PROVIDER, LANE)]["attempts"] = 1
        asyncio.run(finish())
        assert table.rows == {}
    keys = {call.args[0] for call in resolve.await_args_list}
    assert keys == {f"lane-restore-failed:{PROVIDER}:{LANE}:2026-11-29T04:00:00+00:00"}
    assert resolve.await_count == 3


def test_an_entry_that_never_failed_has_nothing_to_resolve(table):
    resolve = AsyncMock(return_value=True)
    service = _service([_lane()], resolve=resolve)
    service.journal_lanes(PROVIDER)
    asyncio.run(service._complete(PROVIDER, LANE))
    resolve.assert_not_awaited()


def test_an_unreachable_inbox_keeps_the_entry_on_completion_and_dismissal(table):
    service = _service([_lane()], resolve=AsyncMock(return_value=False))
    service.journal_lanes(PROVIDER)
    table.rows[(PROVIDER, LANE)]["attempts"] = 1

    asyncio.run(service._complete(PROVIDER, LANE))
    assert (PROVIDER, LANE) in table.rows

    with pytest.raises(RuntimeError):
        asyncio.run(service.dismiss(PROVIDER, LANE))
    assert (PROVIDER, LANE) in table.rows
    assert (PROVIDER, LANE) not in service._dismissed


def test_a_lane_that_was_not_locked_is_not_journaled_nor_restored(table, monkeypatch):
    restorer = _Restorer()
    _use(monkeypatch, restorer)
    service = _service([_lane(), _lane("other")], planner=_Planner(locked={"other"}))

    assert service.journal_lanes(PROVIDER) == 1
    assert set(table.rows) == {(PROVIDER, "other")}
    assert service.reserved_gpus() == {PROVIDER: {0, 1}}


def test_a_lane_whose_lock_was_released_is_dropped_instead_of_loaded(table, monkeypatch):
    restorer = _Restorer()
    _use(monkeypatch, restorer)
    planner = _Planner(locked={LANE})
    service = _service([_lane()], planner=planner)
    service.journal_lanes(PROVIDER)
    service.registry.lanes = []
    planner.locked = set()

    _pass(service)

    assert restorer.added == [] and table.rows == {}
