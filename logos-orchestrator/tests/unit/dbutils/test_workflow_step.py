from __future__ import annotations

from unittest.mock import MagicMock

import pytest

from logos import DBManager
from logos.dbutils import dbmanager


@pytest.fixture(autouse=True)
def _identity_text(monkeypatch):
    # Keep the SQL a plain string so the tests can inspect what is sent to the database.
    monkeypatch.setattr(dbmanager, "text", lambda sql: sql)


def _db(row):
    db = DBManager.__new__(DBManager)
    session = MagicMock()
    session.execute.return_value = MagicMock(fetchone=MagicMock(return_value=row))
    db.session = session
    return db


def _executed(db):
    sql, params = db.session.execute.call_args.args
    return " ".join(str(sql).split()), params


def _assert_filtering_sql(sql):
    assert "FROM ai_workflow_steps s" in sql
    assert "s.confirmed_slo IS NOT NULL" in sql
    assert "s.team_id = :team_id" in sql
    assert "s.tag = :tag" in sql
    assert "recommendation" not in sql


def test_returns_the_confirmed_step():
    db = _db((5, 3, "ux-critical"))
    assert db.get_workflow_step(7, "iris-answer") == {"step_id": 5, "workflow_id": 3, "confirmed_slo": "ux-critical"}
    sql, params = _executed(db)
    _assert_filtering_sql(sql)
    assert params == {"team_id": 7, "tag": "iris-answer"}


def test_other_team_or_unconfirmed_or_unknown_tag_returns_none():
    for team, tag in [(8, "iris-answer"), (7, "no-such-tag")]:
        db = _db(None)
        assert db.get_workflow_step(team, tag) is None
        sql, params = _executed(db)
        _assert_filtering_sql(sql)
        assert params == {"team_id": team, "tag": tag}


def test_injection_style_tag_is_only_a_bound_parameter():
    tag = "x' OR '1'='1"
    db = _db(None)
    assert db.get_workflow_step(7, tag) is None
    sql, params = _executed(db)
    _assert_filtering_sql(sql)
    assert tag not in sql
    assert params == {"team_id": 7, "tag": tag}


def test_old_lookup_name_is_gone():
    assert not hasattr(DBManager, "get_workflow_step_slo")
