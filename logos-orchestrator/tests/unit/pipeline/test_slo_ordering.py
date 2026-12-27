"""Queue ordering by SLO tier, then caller rank, then team priority, then FIFO.

The tier of a request comes from its workflow step; the policy and key priority columns do not influence the
queue. The pipeline overwrites whatever priority the classifier emits with the tier value.
"""

from types import SimpleNamespace

import pytest

from logos import PipelineRequest, RequestPipeline, SchedulingResult, batch_local, main
from logos.auth import _auth_context_from_key_row
from logos.pipeline.request_slo import SloResolution, SloTier
from logos.queue import Priority, PriorityQueueManager


class _FakeClassifier:
    """Mimics ClassificationManager; deliberately emits the policy's own priority value so the test proves the
    pipeline overwrites it."""

    def classify(self, user_prompt, policy, allowed=None, system=None, skip_laura=False):  # noqa: ARG002
        priority = policy.get("priority", 0)
        return [(mid, 1.0, priority) for mid in (allowed or [])]


class _FakeScheduler:
    def __init__(self):
        self.last_request = None

    async def schedule(self, request):
        self.last_request = request
        return SchedulingResult(
            model_id=request.classified_models[0][0],
            provider_id=request.deployments[0]["provider_id"],
            provider_type=request.deployments[0]["type"],
            queue_entry_id=None,
            was_queued=False,
            queue_depth_at_schedule=0,
        )

    def release(self, *args, **kwargs):  # noqa: ARG002
        return None

    def get_total_queue_depth(self):
        return 0

    def update_provider_stats(self, *args, **kwargs):  # noqa: ARG002
        return None


class _StubExecutionContext:
    def __init__(self, model_id, provider_id):
        self.model_id = model_id
        self.provider_id = provider_id


class _FakeContextResolver:
    async def resolve_context(
        self, model_id, provider_id, request_path=None, request_id=None, **kwargs
    ):  # noqa: ARG002
        return _StubExecutionContext(model_id, provider_id)


class _RecordingMonitoring:
    def __init__(self):
        self.enqueue_kwargs = None

    def record_enqueue(self, **kwargs):
        self.enqueue_kwargs = kwargs

    def record_scheduled(self, **kwargs):  # noqa: ARG002
        pass

    def record_provider(self, *args, **kwargs):  # noqa: ARG002
        pass

    def record_complete(self, **kwargs):  # noqa: ARG002
        pass

    def record_provider_metrics(self, *args, **kwargs):  # noqa: ARG002
        pass


def _build_pipeline():
    scheduler = _FakeScheduler()
    monitoring = _RecordingMonitoring()
    pipeline = RequestPipeline(
        classifier=_FakeClassifier(),
        scheduler=scheduler,
        executor=object(),
        context_resolver=_FakeContextResolver(),
        monitoring=monitoring,
    )
    return pipeline, scheduler, monitoring


def _request(**overrides):
    kwargs = dict(
        payload={"messages": [{"role": "user", "content": "hi"}]},
        headers={},
        allowed_models=[27],
        deployments=[{"model_id": 27, "provider_id": 12, "type": "cloud"}],
        policy={"priority": 5},
    )
    kwargs.update(overrides)
    return PipelineRequest(**kwargs)


def _priorities(scheduler):
    return [prio for _, _, prio in scheduler.last_request.classified_models]


async def test_effective_priority_is_tier_value():
    pipeline, scheduler, _monitoring = _build_pipeline()

    result = await pipeline.process(_request(slo_resolution=SloResolution(SloTier.CRITICAL)))

    assert result.success is True
    assert _priorities(scheduler) == [10]


async def test_policy_and_key_priority_ignored():
    pipeline, scheduler, _monitoring = _build_pipeline()

    await pipeline.process(_request(policy={"priority": 10}, slo_resolution=SloResolution(SloTier.BACKGROUND)))

    assert _priorities(scheduler) == [1]


async def test_request_without_tier_is_background():
    pipeline, scheduler, _monitoring = _build_pipeline()

    await pipeline.process(_request(policy=None))

    assert _priorities(scheduler) == [1]


@pytest.mark.parametrize(
    "tier, bucket",
    [(SloTier.CRITICAL, Priority.HIGH), (SloTier.NORMAL, Priority.NORMAL), (SloTier.BACKGROUND, Priority.LOW)],
)
def test_tier_value_maps_to_its_own_bucket(tier, bucket):
    assert Priority.from_int(int(tier)) is bucket


async def test_enqueue_monitoring_uses_tier_priority():
    pipeline, _scheduler, monitoring = _build_pipeline()

    await pipeline.process(_request(slo_resolution=SloResolution(SloTier.CRITICAL)))

    assert monitoring.enqueue_kwargs["initial_priority"] == "high"


async def test_classification_stats_report_tier_priority():
    pipeline, _scheduler, _monitoring = _build_pipeline()

    result = await pipeline.process(_request(slo_resolution=SloResolution(SloTier.NORMAL)))

    assert result.classification_stats["candidates"][0]["priority"] == 5


async def test_environment_rank_reaches_the_scheduler():
    pipeline, scheduler, _monitoring = _build_pipeline()

    await pipeline.process(_request(environment_rank=7))

    assert scheduler.last_request.environment_rank == 7


async def test_team_priority_reaches_the_scheduler():
    pipeline, scheduler, _monitoring = _build_pipeline()

    await pipeline.process(_request(team_priority=10))

    assert scheduler.last_request.team_priority == 10


async def test_team_priority_defaults_to_normal():
    pipeline, scheduler, _monitoring = _build_pipeline()

    await pipeline.process(_request())

    assert scheduler.last_request.team_priority == 5


async def test_environment_rank_defaults_to_lowest():
    pipeline, scheduler, _monitoring = _build_pipeline()

    await pipeline.process(_request())

    assert scheduler.last_request.environment_rank == 0


class _Task:
    def __init__(self, name):
        self.name = name

    def get_id(self):
        return self.name


def test_queue_orders_by_tier_then_environment_then_fifo():
    mgr = PriorityQueueManager()
    entries = [
        ("background-prod", SloTier.BACKGROUND, 7),
        ("normal-service", SloTier.NORMAL, 1),
        ("normal-prod", SloTier.NORMAL, 7),
        ("critical-test", SloTier.CRITICAL, 6),
        ("normal-prod-later", SloTier.NORMAL, 7),
    ]
    for name, tier, env_rank in entries:
        mgr.enqueue(
            _Task(name),
            model_id=5,
            priority=Priority.from_int(int(tier)),
            raw_priority=int(tier),
            environment_rank=env_rank,
        )

    order = [mgr.dequeue(5).get_id() for _ in entries]

    assert order == ["critical-test", "normal-prod", "normal-prod-later", "normal-service", "background-prod"]


def test_queue_orders_every_rank_then_team_priority_then_fifo():
    """production, test, logos admin, app admin, app developer, service, local batch."""
    mgr = PriorityQueueManager()
    entries = [
        ("batch", -1, 10),
        ("service", 1, 10),
        ("developer", 3, 10),
        ("app-admin", 4, 10),
        ("logos-admin", 5, 10),
        ("test", 6, 1),
        ("prod-low-team", 7, 1),
        ("prod-high-team", 7, 10),
    ]
    for name, rank, team_priority in reversed(entries):
        mgr.enqueue(
            _Task(name),
            model_id=5,
            priority=Priority.LOW,
            raw_priority=1,
            environment_rank=rank,
            team_priority=team_priority,
        )

    order = [mgr.dequeue(5).get_id() for _ in entries]

    assert order == [
        "prod-high-team",
        "prod-low-team",
        "test",
        "logos-admin",
        "app-admin",
        "developer",
        "service",
        "batch",
    ]


def test_unset_team_priority_ranks_as_normal():
    mgr = PriorityQueueManager()
    mgr.enqueue(_Task("low"), model_id=5, priority=Priority.LOW, raw_priority=1, environment_rank=3, team_priority=1)
    mgr.enqueue(_Task("unset"), model_id=5, priority=Priority.LOW, raw_priority=1, environment_rank=3)
    mgr.enqueue(_Task("high"), model_id=5, priority=Priority.LOW, raw_priority=1, environment_rank=3, team_priority=10)

    assert [mgr.dequeue(5).get_id() for _ in range(3)] == ["high", "unset", "low"]


def _key_row(**overrides):
    row = {
        "id": 1,
        "key_value": "lg-test",
        "name": "k",
        "key_type": "developer",
        "team_id": 3,
        "user_id": 13,
        "environment": None,
        "log": "BILLING",
        "settings": {},
        "role": "app_developer",
        "team_priority": 10,
    }
    row.update(overrides)
    return row


def test_auth_context_carries_team_priority_and_role():
    auth = _auth_context_from_key_row(_key_row())

    assert auth.team_priority == 10
    assert auth.user_role == "app_developer"


@pytest.mark.parametrize("value", [None, 0])
def test_auth_context_unset_team_priority_is_normal(value):
    assert _auth_context_from_key_row(_key_row(team_priority=value)).team_priority == 5
    assert _auth_context_from_key_row(_key_row(team_id=None, team_priority=None)).team_priority == 5


def test_main_ranks_non_production_keys_by_owner_role():
    for role, expected in [("logos_admin", 5), ("app_admin", 4), ("app_developer", 3), (None, 1)]:
        auth = SimpleNamespace(team_id=None, environment=None, user_role=role)
        _resolution, rank = main.build_slo_fields(auth, {})
        assert rank == expected


def test_main_ranks_production_and_test_keys_by_environment_not_role():
    for environment, expected in [("production", 7), ("test", 6)]:
        auth = SimpleNamespace(team_id=None, environment=environment, user_role="logos_admin")
        _resolution, rank = main.build_slo_fields(auth, {})
        assert rank == expected


def test_main_ranks_by_environment_type_over_the_environment_text():
    for environment_type, environment, expected in [
        ("production", "staging-eu", 7),
        ("test", "production", 6),
        ("development", "production", 5),
        ("other", "test", 5),
    ]:
        auth = SimpleNamespace(
            team_id=None, environment=environment, environment_type=environment_type, user_role="logos_admin"
        )
        _resolution, rank = main.build_slo_fields(auth, {})
        assert rank == expected


class _FakeSloDB:
    def __init__(self, step):
        self._step = step
        self.calls = []

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False

    def get_workflow_step(self, team_id, tag):
        self.calls.append((team_id, tag))
        return self._step


def _unopened_db(monkeypatch):
    """Replace DBManager with a call-recording factory; the returned list stays empty if it is never opened."""
    opened = []
    monkeypatch.setattr(main, "DBManager", lambda: opened.append(1))
    return opened


def test_main_builds_request_with_resolution(monkeypatch):
    db = _FakeSloDB({"step_id": 5, "workflow_id": 3, "confirmed_slo": "ux-critical"})
    monkeypatch.setattr(main, "DBManager", lambda: db)
    auth = SimpleNamespace(team_id=7, environment="production", user_role=None)

    resolution, rank = main.build_slo_fields(auth, {"X-Logos-Workflow-Tag": "checkout"})

    assert resolution == SloResolution(SloTier.CRITICAL, "checkout", 3, 5, "ux-critical")
    assert rank == 7
    assert db.calls == [(7, "checkout")]


def test_main_skips_lookup_without_tag(monkeypatch):
    opened = _unopened_db(monkeypatch)
    auth = SimpleNamespace(team_id=7, environment="test", user_role=None)

    resolution, rank = main.build_slo_fields(auth, {})

    assert resolution == SloResolution()
    assert rank == 6
    assert opened == []


def test_local_batch_is_background(monkeypatch):
    class _KeyDB:
        def __enter__(self):
            return self

        def __exit__(self, *exc):
            return False

        def get_api_key_by_id(self, api_key_id):
            return {
                "id": 11,
                "key_value": "lg-test",
                "name": "k",
                "key_type": "user",
                "team_id": 3,
                "user_id": 13,
                "environment": "production",
                "log": "BILLING",
                "settings": {},
                "team_priority": 10,
            }

    monkeypatch.setattr(batch_local, "DBManager", _KeyDB)
    opened = _unopened_db(monkeypatch)

    auth = batch_local.auth_context_for_key(11)
    resolution, rank = main.build_slo_fields(auth, {"logos_key": auth.key_value})

    assert resolution == SloResolution()
    assert rank == -1
    assert opened == []


def test_main_falls_back_to_background_when_the_database_cannot_be_opened(monkeypatch):
    def broken():
        raise RuntimeError("database down")

    monkeypatch.setattr(main, "DBManager", broken)
    auth = SimpleNamespace(team_id=7, environment="production", user_role=None)

    resolution, rank = main.build_slo_fields(auth, {"X-Logos-Workflow-Tag": "checkout"})

    assert resolution == SloResolution()
    assert rank == 7


@pytest.mark.parametrize("tag", ["has space", "x" * 129])
def test_main_never_looks_up_an_unsafe_tag(monkeypatch, tag):
    opened = _unopened_db(monkeypatch)
    auth = SimpleNamespace(team_id=7, environment="test", user_role=None)

    resolution, rank = main.build_slo_fields(auth, {"X-Logos-Workflow-Tag": tag})

    assert resolution == SloResolution()
    assert rank == 6
    assert opened == []


async def test_async_fields_look_up_a_tagged_request_off_the_loop(monkeypatch):
    import threading

    threads = []

    class _ThreadRecordingDB(_FakeSloDB):
        def get_workflow_step(self, team_id, tag):
            threads.append(threading.current_thread())
            return super().get_workflow_step(team_id, tag)

    db = _ThreadRecordingDB({"step_id": 5, "workflow_id": 3, "confirmed_slo": "ux-critical"})
    monkeypatch.setattr(main, "DBManager", lambda: db)
    auth = SimpleNamespace(team_id=7, environment="production", user_role=None)

    resolution, rank = await main.build_slo_fields_async(auth, {"X-Logos-Workflow-Tag": "checkout"})

    assert resolution == SloResolution(SloTier.CRITICAL, "checkout", 3, 5, "ux-critical")
    assert rank == 7
    assert threads and threads[0] is not threading.main_thread()


async def test_async_fields_skip_the_thread_hop_without_a_tag(monkeypatch):
    opened = _unopened_db(monkeypatch)

    def no_thread(*_args, **_kwargs):
        raise AssertionError("an untagged request must not use the thread pool")

    monkeypatch.setattr(main.asyncio, "to_thread", no_thread)
    auth = SimpleNamespace(team_id=7, environment="test", user_role=None)

    resolution, rank = await main.build_slo_fields_async(auth, {})

    assert resolution == SloResolution()
    assert rank == 6
    assert opened == []
