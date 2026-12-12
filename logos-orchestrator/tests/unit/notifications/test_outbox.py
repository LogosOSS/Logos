"""Tests for the notification queue writer.

The orchestrator publishes nothing itself: it writes one outbox row and the
application server publishes it. The row must carry what the notice says, and a
repeated write of the same event key must not become a second row.
"""

from __future__ import annotations

from typing import Any, Dict, List

import pytest

from logos.notifications import outbox as outbox_module
from logos.notifications.outbox import enqueue_notification


class FakeResult:
    pass


class FakeSession:
    def __init__(self) -> None:
        self.statements: List[Any] = []
        self.parameters: List[Dict[str, Any]] = []
        self.commits = 0

    def execute(self, statement, parameters=None):
        self.statements.append(str(statement))
        self.parameters.append(parameters)
        return FakeResult()

    def commit(self) -> None:
        self.commits += 1


class FakeDBManager:
    """Stands in for DBManager: records what the writer asked for."""

    def __init__(self, session: FakeSession):
        self.session = session

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False


@pytest.fixture
def session(monkeypatch) -> FakeSession:
    session = FakeSession()
    monkeypatch.setattr(outbox_module, "DBManager", lambda: FakeDBManager(session))
    monkeypatch.setattr(outbox_module, "text", lambda sql: sql)
    return session


def test_a_notice_is_queued_as_one_row(session):
    result = enqueue_notification(
        "deployment",
        "node-a now runs v2",
        body="drained in 3 s",
        payload={"node": "node-a"},
        targets=[{"kind": "role", "role": "logos_admin"}],
        event_key="deployment:1:d1",
    )

    assert result is True
    assert session.commits == 1
    statement, parameters = session.statements[0], session.parameters[0]
    assert "INSERT INTO notification_outbox" in statement
    # A repeated write of the same event key must not queue a second notice.
    assert "ON CONFLICT (event_key) DO NOTHING" in statement
    assert parameters["event_key"] == "deployment:1:d1"
    assert parameters["notification_type"] == "deployment"
    assert parameters["title"] == "node-a now runs v2"
    assert parameters["body"] == "drained in 3 s"
    assert parameters["payload"] == '{"node": "node-a"}'
    assert parameters["targets"] == '[{"kind": "role", "role": "logos_admin"}]'


def test_a_notice_without_an_event_key_is_not_queued(session):
    """Without a key a retry would queue a second notice, so nothing is written."""
    assert enqueue_notification("budget_hit", "Budget hit") is False
    assert session.statements == []


def test_a_missing_column_defaults_to_null_and_no_targets(session):
    enqueue_notification("budget_hit", "Budget hit", event_key="budget:1")

    parameters = session.parameters[0]
    assert parameters["body"] is None
    assert parameters["payload"] is None
    assert parameters["targets"] == "[]"


def test_a_database_failure_is_reported_and_does_not_raise(session, monkeypatch):
    def explode():
        raise RuntimeError("database down")

    monkeypatch.setattr(outbox_module, "DBManager", explode)

    assert enqueue_notification("budget_hit", "Budget hit", event_key="budget:1") is False
