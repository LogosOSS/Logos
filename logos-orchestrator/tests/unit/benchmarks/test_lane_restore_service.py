"""Lanes a calibration stops come back; one that does not is reported."""

import asyncio
from datetime import UTC, datetime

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
        monkeypatch.setattr(journal, "forget_model", self.forget_model)
        monkeypatch.setattr(journal, "mark_failed", self.mark_failed)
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
                    "attempts": 0,
                    "next_attempt_at": None,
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

    def forget_model(self, model_name):
        keys = [k for k, row in self.rows.items() if row["model_name"] == model_name]
        for key in keys:
            del self.rows[key]
        return keys

    def mark_failed(self, provider_id, lane_id, delay_s):  # noqa: ARG002
        row = self.rows[(provider_id, lane_id)]
        row.update(attempts=row["attempts"] + 1)
        row["due"] = False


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

    def is_lane_locked(self, provider_id, lane_id):  # noqa: ARG002
        return self.locked is None or lane_id in self.locked

    def is_worker_locked(self, provider_id):  # noqa: ARG002
        return False


@pytest.fixture
def table(monkeypatch):
    return _Journal(monkeypatch)


def _service(lanes, planner=None):
    return LaneRestoreService(_Registry(lanes), planner or _Planner())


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


def test_an_operator_unload_drops_the_entry_and_its_reservation(table):
    service = _service([_lane()], planner=_Planner(locked={LANE}))
    service.journal_lanes(PROVIDER)
    service.forget(PROVIDER, LANE)
    assert table.rows == {} and service.reserved_gpus() == {}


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


def test_an_awake_lane_waits_while_a_sleeper_on_its_gpus_is_still_to_come_back(table, monkeypatch):
    restorer = _Restorer(fail=1)  # the sleeper's first load fails
    _use(monkeypatch, restorer)
    service = _service([_lane("a-awake"), _lane("b-sleeper", sleeping=True), _lane("c-apart", gpus="2")])
    service.journal_lanes(PROVIDER)
    service.registry.lanes = []

    _pass(service)

    # The awake lane on the sleeper's GPUs is deferred; a lane elsewhere is not.
    assert restorer.added == ["c-apart"]
    assert set(table.rows) == {(PROVIDER, "a-awake"), (PROVIDER, "b-sleeper")}

    table.rows[(PROVIDER, "b-sleeper")]["due"] = True
    _pass(service)

    assert restorer.added == ["c-apart", "b-sleeper", "a-awake"]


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


def test_an_unloaded_lane_is_not_loaded_by_a_pass_that_already_started(table, monkeypatch):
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
        await asyncio.to_thread(service.forget, PROVIDER, "b-lane")
        restorer.gate.set()
        await asyncio.gather(*service._tasks.values())

    asyncio.run(run())

    assert restorer.added == ["a-lane"]
    assert (PROVIDER, "b-lane") not in table.rows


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


def test_an_unload_keeps_the_gpus_of_other_pending_lanes_reserved(table):
    lanes = [_lane("a-lane", gpus="0"), _lane("b-lane", gpus="1")]
    service = _service(lanes, planner=_Planner(locked={"a-lane", "b-lane"}))
    service.journal_lanes(PROVIDER)

    service.forget(PROVIDER, "a-lane")

    assert service.reserved_gpus() == {PROVIDER: {1}}


def test_the_backoff_of_a_locked_lane_survives_a_thousand_failures(table, monkeypatch):
    seen = []
    monkeypatch.setattr(journal, "mark_failed", lambda pid, lane, delay: seen.append(delay))
    service = _service([_lane()], planner=_Planner(locked={LANE}))
    service.journal_lanes(PROVIDER)
    row = {**table.rows[(PROVIDER, LANE)], "attempts": 5000}

    asyncio.run(service._record_failure(PROVIDER, row, RuntimeError("no room")))

    assert seen == [module.MAX_LOCKED_DELAY_S]


def test_a_deleted_model_is_not_put_back_whether_or_not_a_lane_is_live(table, monkeypatch):
    restorer = _Restorer()
    _use(monkeypatch, restorer)
    service = _service([_lane()])
    service.journal_lanes(PROVIDER)
    # The calibration removed the lane: nothing live remains that a deletion could find.
    service.registry.lanes = []

    assert service.forget_model(_lane()["model"]) == 1

    assert table.rows == {} and service.reserved_gpus() == {}
    assert (PROVIDER, LANE) in service._unloaded
    _pass(service)
    assert restorer.added == []
    # Another model of the worker is left alone.
    assert service.forget_model("org/other") == 0


def test_unloading_a_whole_worker_fences_every_journaled_lane(table):
    service = _service([_lane()])
    service.journal_lanes(PROVIDER)

    service.forget(PROVIDER)

    assert (PROVIDER, LANE) in service._unloaded


def test_an_unload_is_forgotten_once_the_lane_is_journaled_again(table, monkeypatch):
    restorer = _Restorer()
    _use(monkeypatch, restorer)
    service = _service([_lane()])
    service.journal_lanes(PROVIDER)
    service.forget(PROVIDER, LANE)
    service.journal_lanes(PROVIDER)
    service.registry.lanes = []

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


def test_an_unload_between_two_commands_of_one_restore_stops_the_second(table, monkeypatch):
    restorer = _Restorer()
    _use(monkeypatch, restorer)
    service = _service([_lane()])
    service.journal_lanes(PROVIDER)
    service.registry.lanes = [_lane(state="error")]  # removed first, then loaded again

    async def run():
        restorer.remove_gate, restorer.waiting = asyncio.Event(), asyncio.Event()
        await service.kick()
        await restorer.waiting.wait()  # the removal is on its way
        await asyncio.to_thread(service.forget, PROVIDER, LANE)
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
            _lane("draining", state="running", transition="draining"),
            _lane("leaving", state="running", transition="stopping"),
        ]
    )

    assert service.journal_lanes(PROVIDER) == 3
    assert table.rows[(PROVIDER, "waking")]["sleeping"] is False
    assert table.rows[(PROVIDER, "dozing")]["sleeping"] is True
    assert table.rows[(PROVIDER, "draining")]["sleeping"] is True
    assert (PROVIDER, "leaving") not in table.rows
