"""A request resolved to a confirmed workflow step is attributed on its log row; other requests write nothing."""

from unittest.mock import MagicMock

import pytest

from logos import MonitoringRecorder, PipelineRequest, RequestPipeline
from logos.dbutils import dbmanager
from logos.dbutils.dbmanager import DBManager
from logos.pipeline.request_slo import SloResolution, SloTier

from ..pipeline.test_slo_ordering import _FakeClassifier, _FakeContextResolver, _FakeScheduler

_RESOLVED = SloResolution(SloTier.CRITICAL, "checkout", 3, 5, "ux-critical")
_ATTRIBUTION = {
    "workflow_tag": "checkout",
    "workflow_id": 3,
    "workflow_step_id": 5,
    "request_slo": "ux-critical",
}


class _RecordingMonitoring:
    def __init__(self, fail=False):
        self.fail = fail
        self.attributions = []

    def record_enqueue(self, **kwargs):  # noqa: ARG002
        pass

    def record_workflow_attribution(self, request_id, **fields):
        self.attributions.append((request_id, fields))
        if self.fail:
            raise RuntimeError("write failed")

    def __getattr__(self, name):
        if name.startswith("record_"):
            return lambda *args, **kwargs: None
        raise AttributeError(name)


class _NoCandidateClassifier:
    def classify(self, user_prompt, policy, allowed=None, system=None, skip_laura=False):  # noqa: ARG002
        return []


def _pipeline(monitoring, classifier=None):
    return RequestPipeline(
        classifier=classifier or _FakeClassifier(),
        scheduler=_FakeScheduler(),
        executor=object(),
        context_resolver=_FakeContextResolver(),
        monitoring=monitoring,
    )


def _request(resolution):
    return PipelineRequest(
        payload={"messages": [{"role": "user", "content": "hi"}]},
        headers={},
        allowed_models=[27],
        deployments=[{"model_id": 27, "provider_id": 12, "type": "cloud"}],
        policy={},
        request_id="req-1",
        slo_resolution=resolution,
    )


async def test_tagged_request_records_the_four_values():
    monitoring = _RecordingMonitoring()

    result = await _pipeline(monitoring).process(_request(_RESOLVED))

    assert result.success is True
    assert monitoring.attributions == [("req-1", _ATTRIBUTION)]


@pytest.mark.parametrize("resolution", [SloResolution(), SloResolution(SloTier.CRITICAL)])
async def test_untagged_request_writes_nothing(resolution):
    monitoring = _RecordingMonitoring()

    result = await _pipeline(monitoring).process(_request(resolution))

    assert result.success is True
    assert monitoring.attributions == []


async def test_resolved_request_failing_classification_is_attributed_once():
    monitoring = _RecordingMonitoring()

    result = await _pipeline(monitoring, _NoCandidateClassifier()).process(_request(_RESOLVED))

    assert result.success is False
    assert monitoring.attributions == [("req-1", _ATTRIBUTION)]


@pytest.mark.parametrize("resolution", [SloResolution(), SloResolution(SloTier.CRITICAL)])
async def test_unresolved_request_failing_classification_writes_nothing(resolution):
    monitoring = _RecordingMonitoring()

    result = await _pipeline(monitoring, _NoCandidateClassifier()).process(_request(resolution))

    assert result.success is False
    assert monitoring.attributions == []


async def test_failing_attribution_does_not_fail_the_request():
    monitoring = _RecordingMonitoring(fail=True)

    result = await _pipeline(monitoring).process(_request(_RESOLVED))

    assert result.success is True
    assert len(monitoring.attributions) == 1


def _recorder(update):
    class _DB:
        def __enter__(self):
            return self

        def __exit__(self, *exc):
            return False

        update_request_log_metrics = staticmethod(update)

    return MonitoringRecorder(db_factory=lambda: _DB())


def test_recorder_writes_the_attribution_through_the_log_update():
    calls = []
    recorder = _recorder(lambda **kwargs: calls.append(kwargs))

    recorder.record_workflow_attribution("req-1", **_ATTRIBUTION)

    assert calls == [{"request_id": "req-1", **_ATTRIBUTION}]


def test_recorder_swallows_a_failing_log_write():
    def boom(**kwargs):
        raise RuntimeError("db down")

    _recorder(boom).record_workflow_attribution("req-1", **_ATTRIBUTION)


def test_log_update_accepts_the_attribution_columns(monkeypatch):
    monkeypatch.setattr(dbmanager, "text", lambda sql: sql)
    db = DBManager.__new__(DBManager)
    db.session = MagicMock()

    db.update_log_entry_metrics(request_id="req-1", **_ATTRIBUTION)

    sql, params = db.session.execute.call_args.args
    for column, value in _ATTRIBUTION.items():
        assert f"{column} = :{column}" in sql
        assert params[column] == value
    assert params["lookup_request_id"] == "req-1"
