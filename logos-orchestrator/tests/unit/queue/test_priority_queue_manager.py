from datetime import datetime, timedelta

from logos.queue import Priority, PriorityQueueManager
from logos.queue import priority_queue as priority_queue_module


class DummyTask:
    def __init__(self, tid):
        self._id = tid

    def get_id(self):
        return self._id


class _FakeDateTime(datetime):
    """Deterministic, strictly increasing now() for FIFO assertions."""

    counter = 0

    @classmethod
    def now(cls, tz=None):  # noqa: ARG003
        cls.counter += 1
        return datetime(2026, 1, 1) + timedelta(seconds=cls.counter)

    @classmethod
    def reset(cls):
        cls.counter = 0


def test_backward_compat_provider_id_kwarg_ignored():
    """provider_id kwarg is accepted and silently ignored (backward compat)."""
    mgr = PriorityQueueManager()
    mgr.enqueue(DummyTask(1), model_id=5, provider_id=99, priority=Priority.NORMAL)
    state = mgr.get_state(5, provider_id=99)
    assert state.normal == 1
    task = mgr.dequeue(5, provider_id=99)
    assert task.get_id() == 1


def test_has_cold_queued_entries_false_when_no_cold_flag():
    mgr = PriorityQueueManager()
    mgr.enqueue(DummyTask(1), model_id=5, provider_id=1, priority=Priority.NORMAL)
    assert mgr.has_cold_queued_entries(5, 1) is False


def test_has_cold_queued_entries_true_when_any_entry_flagged():
    mgr = PriorityQueueManager()
    mgr.enqueue(DummyTask(1), model_id=5, provider_id=1, priority=Priority.NORMAL)
    mgr.enqueue(
        DummyTask(2),
        model_id=5,
        provider_id=1,
        priority=Priority.HIGH,
        is_cold_at_queue=True,
    )
    assert mgr.has_cold_queued_entries(5, 1) is True


def test_has_cold_queued_entries_provider_id_ignored():
    """Model-only queue: provider_id arg is accepted but ignored. Any cold-
    flagged entry on the model is visible regardless of which provider_id the
    caller passes (queue is shared across providers)."""
    mgr = PriorityQueueManager()
    mgr.enqueue(
        DummyTask(1),
        model_id=5,
        provider_id=1,
        priority=Priority.NORMAL,
        is_cold_at_queue=True,
    )
    assert mgr.has_cold_queued_entries(5, 1) is True
    # provider_id=2 still sees the same cold-queued entry.
    assert mgr.has_cold_queued_entries(5, 2) is True


def test_has_cold_queued_entries_scoped_to_model():
    mgr = PriorityQueueManager()
    mgr.enqueue(
        DummyTask(1),
        model_id=5,
        provider_id=1,
        priority=Priority.NORMAL,
        is_cold_at_queue=True,
    )
    # Different model on the same provider: no cold-queued entries.
    assert mgr.has_cold_queued_entries(6, 1) is False


def test_has_cold_queued_entries_clears_after_dequeue():
    mgr = PriorityQueueManager()
    mgr.enqueue(
        DummyTask(1),
        model_id=5,
        provider_id=1,
        priority=Priority.NORMAL,
        is_cold_at_queue=True,
    )
    assert mgr.has_cold_queued_entries(5, 1) is True
    mgr.dequeue(5, provider_id=1)
    assert mgr.has_cold_queued_entries(5, 1) is False


def test_environment_rank_orders_within_equal_priority():
    """Within one priority, production (7) dequeues before test (6), logos admin (5), app admin (4),
    app developer (3) and service or unknown (1)."""
    mgr = PriorityQueueManager()
    for tid, rank in ((1, 1), (2, 3), (3, 4), (4, 5), (5, 6), (6, 7)):
        mgr.enqueue(DummyTask(tid), model_id=5, priority=Priority.NORMAL, environment_rank=rank)

    assert [mgr.dequeue(5).get_id() for _ in range(6)] == [6, 5, 4, 3, 2, 1]


def test_team_priority_orders_teams_within_equal_environment_rank():
    """Inside one tier and environment rank, the higher team priority dequeues first; equal values stay FIFO."""
    mgr = PriorityQueueManager()
    for tid, team_priority in ((1, 1), (2, 5), (3, 10), (4, 5)):
        mgr.enqueue(
            DummyTask(tid),
            model_id=5,
            priority=Priority.NORMAL,
            environment_rank=7,
            team_priority=team_priority,
        )

    assert [mgr.dequeue(5).get_id() for _ in range(4)] == [3, 2, 4, 1]


def test_unset_team_priority_counts_as_normal():
    """An unranked team (default) sits between a Low and a High team, level with Normal."""
    mgr = PriorityQueueManager()
    mgr.enqueue(DummyTask(1), model_id=5, priority=Priority.NORMAL, environment_rank=3, team_priority=1)
    mgr.enqueue(DummyTask(2), model_id=5, priority=Priority.NORMAL, environment_rank=3)
    mgr.enqueue(DummyTask(3), model_id=5, priority=Priority.NORMAL, environment_rank=3, team_priority=5)
    mgr.enqueue(DummyTask(4), model_id=5, priority=Priority.NORMAL, environment_rank=3, team_priority=10)

    assert [mgr.dequeue(5).get_id() for _ in range(4)] == [4, 2, 3, 1]


def test_environment_rank_outranks_team_priority():
    """A production key of a low-ranked team still dequeues before a test key of a high-ranked team."""
    mgr = PriorityQueueManager()
    mgr.enqueue(DummyTask(1), model_id=5, priority=Priority.NORMAL, environment_rank=6, team_priority=10)
    mgr.enqueue(DummyTask(2), model_id=5, priority=Priority.NORMAL, environment_rank=7, team_priority=1)

    assert mgr.dequeue(5).get_id() == 2
    assert mgr.dequeue(5).get_id() == 1


def test_tier_outranks_team_priority():
    """The SLO tier decides first: a higher tier beats any team priority in a lower tier."""
    mgr = PriorityQueueManager()
    mgr.enqueue(DummyTask(1), model_id=5, priority=Priority.LOW, raw_priority=1, environment_rank=7, team_priority=10)
    mgr.enqueue(DummyTask(2), model_id=5, priority=Priority.HIGH, raw_priority=10, environment_rank=1, team_priority=1)

    assert mgr.dequeue(5).get_id() == 2
    assert mgr.dequeue(5).get_id() == 1


def test_background_batch_rank_dequeues_after_every_environment_rank():
    """A request ranked -1 (local batch) trails production (7), test (6) and service (1) in the same priority."""
    mgr = PriorityQueueManager()
    for tid, rank in ((1, -1), (2, 1), (3, 6), (4, 7)):
        mgr.enqueue(DummyTask(tid), model_id=5, priority=Priority.LOW, environment_rank=rank)

    assert [mgr.dequeue(5).get_id() for _ in range(4)] == [4, 3, 2, 1]


def test_environment_rank_default_zero_waits_behind_ranked_traffic():
    """Callers that do not set a rank (benchmarks, internal jobs) queue at
    rank 0 and wait behind ranked traffic of the same priority."""
    mgr = PriorityQueueManager()
    mgr.enqueue(DummyTask(1), model_id=5, priority=Priority.NORMAL)  # no rank → 0
    mgr.enqueue(DummyTask(2), model_id=5, priority=Priority.NORMAL, environment_rank=1)

    assert mgr.dequeue(5).get_id() == 2
    assert mgr.dequeue(5).get_id() == 1


def test_fifo_within_equal_priority_and_rank(monkeypatch):
    _FakeDateTime.reset()
    monkeypatch.setattr(priority_queue_module, "datetime", _FakeDateTime)
    mgr = PriorityQueueManager()
    for tid in (1, 2, 3):
        mgr.enqueue(DummyTask(tid), model_id=5, priority=Priority.NORMAL, environment_rank=1)

    assert mgr.dequeue(5).get_id() == 1
    assert mgr.dequeue(5).get_id() == 2
    assert mgr.dequeue(5).get_id() == 3


def test_raw_priority_refines_ordering_inside_a_bucket():
    """Raw priorities between the 1/5/10 buckets keep their exact value: a
    raw 7 dequeues before a plain 5 inside NORMAL."""
    mgr = PriorityQueueManager()
    mgr.enqueue(DummyTask(1), model_id=5, priority=Priority.NORMAL, raw_priority=5, environment_rank=0)
    mgr.enqueue(DummyTask(2), model_id=5, priority=Priority.NORMAL, raw_priority=7, environment_rank=0)

    assert mgr.dequeue(5).get_id() == 2
    assert mgr.dequeue(5).get_id() == 1


def test_default_raw_priority_ranks_with_explicit_normal_by_environment_rank():
    """A request with everything unset resolves to NORMAL's raw value (5), so it
    sits level with explicit NORMAL (5) traffic in the same bucket and the
    environment-rank tiebreak applies between them."""
    mgr = PriorityQueueManager()
    # Default caller (production key, rank 2) resolved to NORMAL's raw 5 ...
    mgr.enqueue(
        DummyTask(1),
        model_id=5,
        priority=Priority.from_int(int(Priority.NORMAL)),
        raw_priority=int(Priority.NORMAL),
        environment_rank=2,
    )
    # ... next to an explicit NORMAL (raw 5) other-environment request (rank 0).
    mgr.enqueue(DummyTask(2), model_id=5, priority=Priority.NORMAL, raw_priority=5, environment_rank=0)

    # Same bucket, same raw: the higher environment rank dequeues first.
    assert mgr.dequeue(5).get_id() == 1
    assert mgr.dequeue(5).get_id() == 2


def test_bucket_still_dominates_raw_priority_and_environment_rank():
    """A HIGH entry (raw 10) dequeues before any NORMAL entry, whatever its
    raw value or environment rank; the bucket comes first."""
    mgr = PriorityQueueManager()
    mgr.enqueue(DummyTask(1), model_id=5, priority=Priority.NORMAL, raw_priority=7, environment_rank=2)
    mgr.enqueue(DummyTask(2), model_id=5, priority=Priority.HIGH, raw_priority=10, environment_rank=0)

    assert mgr.dequeue(5).get_id() == 2
    assert mgr.dequeue(5).get_id() == 1


def test_environment_rank_beats_raw_priority_only_inside_the_same_bucket():
    """Across buckets the raw priority decides; a rank-0 HIGH entry still
    beats a rank-2 NORMAL entry."""
    mgr = PriorityQueueManager()
    mgr.enqueue(DummyTask(1), model_id=5, priority=Priority.NORMAL, raw_priority=5, environment_rank=2)
    mgr.enqueue(DummyTask(2), model_id=5, priority=Priority.HIGH, raw_priority=10, environment_rank=0)

    assert mgr.dequeue(5).get_id() == 2


def test_move_priority_preserves_environment_rank():
    """Escalation changes the bucket, not the caller's tiebreak rank: a rank-7
    entry escalated to HIGH still dequeues before a rank-1 HIGH entry."""
    mgr = PriorityQueueManager()
    low = mgr.enqueue(DummyTask(1), model_id=5, priority=Priority.HIGH, environment_rank=1)
    normal_prod = mgr.enqueue(DummyTask(2), model_id=5, priority=Priority.NORMAL, environment_rank=7)

    assert mgr.move_priority(normal_prod, Priority.HIGH) is True

    assert mgr.dequeue(5).get_id() == 2  # escalated production entry, rank preserved
    assert mgr.dequeue(5).get_id() == 1
    assert mgr.get_entry_info(low) is None


def test_move_priority_preserves_team_priority():
    """An escalated entry keeps its team priority: it still beats a same-rank HIGH entry of a lower team."""
    mgr = PriorityQueueManager()
    mgr.enqueue(DummyTask(1), model_id=5, priority=Priority.HIGH, environment_rank=3, team_priority=1)
    escalated = mgr.enqueue(DummyTask(2), model_id=5, priority=Priority.NORMAL, environment_rank=3, team_priority=10)

    assert mgr.move_priority(escalated, Priority.HIGH) is True
    assert mgr.get_entry_info(escalated).team_priority == 10

    assert mgr.dequeue(5).get_id() == 2
    assert mgr.dequeue(5).get_id() == 1


def test_queued_entries_are_countable_by_caller_key():
    mgr = PriorityQueueManager()
    mgr.enqueue(DummyTask(1), model_id=5, api_key_id=7)
    mgr.enqueue(DummyTask(2), model_id=5, api_key_id=7)
    mgr.enqueue(DummyTask(3), model_id=5, api_key_id=9)
    mgr.enqueue(DummyTask(4), model_id=5)

    assert mgr.get_queued_by_api_key(5) == {7: 2, 9: 1}
    assert mgr.get_queued_by_api_key(99) == {}
