"""The typed model name reaches log_entry.requested_model only for alias requests."""

import json
from types import SimpleNamespace
from unittest.mock import MagicMock, patch

import pytest

import logos as main
from logos.dbutils import dbmanager as dbmanager_module
from logos.dbutils.dbmanager import DBManager
from logos.logosnode_snapshot import _resolve_requested_model_name, requested_model_for_log
from logos.routers import user_facing as user_facing_mod

_MODELS = [{"id": 32, "name": "synthetic-large", "aliases": ["team-default"]}]


@pytest.mark.parametrize(
    ("typed", "canonical", "expected"),
    [
        ("team-default", "synthetic-large", "team-default"),
        ("  Team-Default ", "synthetic-large", "Team-Default"),
        ("claude-synthetic-large", "synthetic-large", "claude-synthetic-large"),
        ("synthetic-large", "synthetic-large", None),
        ("SYNTHETIC-LARGE", "synthetic-large", None),
        ("team-default", None, None),
        ("", "synthetic-large", None),
        (None, "synthetic-large", None),
    ],
)
def test_requested_model_for_log_keeps_only_non_canonical_names(typed, canonical, expected):
    assert requested_model_for_log(typed, canonical) == expected


class _RecordingDB:
    def __init__(self, calls):
        self.calls = calls

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def resolve_proxy_model(self, api_key_id, requested_name):  # noqa: ARG002
        resolved = _resolve_requested_model_name(requested_name, _MODELS)
        return None if resolved is None else (32, resolved)

    def update_log_entry_metrics(self, **fields):
        self.calls.append(fields)


async def _run_proxy_mode(monkeypatch, typed, log_id):
    calls = []
    monkeypatch.setattr(main, "DBManager", lambda: _RecordingDB(calls))
    seen = {}

    async def fake_resource_mode(**kwargs):
        seen.update(kwargs)
        return {"status": "resource"}

    monkeypatch.setattr(main, "_execute_resource_mode", fake_resource_mode)
    result = await main._execute_proxy_mode(
        body={"model": typed},
        headers={},
        auth=MagicMock(api_key_id=1, resolved_proxy_model=None),
        deployments=[{"model_id": 32, "provider_id": 13}],
        log_id=log_id,
        is_async_job=False,
    )
    assert result == {"status": "resource"}
    assert seen["body"]["model"] == "synthetic-large"
    return calls


async def test_alias_request_updates_an_inserted_log_row(monkeypatch):
    calls = await _run_proxy_mode(monkeypatch, "team-default", 41)
    assert calls == [{"log_id": 41, "requested_model": "team-default"}]


async def test_canonical_request_leaves_requested_model_null(monkeypatch):
    calls = await _run_proxy_mode(monkeypatch, "Synthetic-Large", 41)
    assert calls == []


async def test_alias_request_puts_the_name_into_a_deferred_insert(monkeypatch):
    pending = main._PendingLog({"api_key_id": 1, "log_level": "BILLING"})
    calls = await _run_proxy_mode(monkeypatch, "team-default", pending)
    assert calls == []
    assert pending.fields["requested_model"] == "team-default"


async def test_canonical_request_keeps_a_deferred_insert_unchanged(monkeypatch):
    pending = main._PendingLog({"api_key_id": 1, "log_level": "BILLING"})
    await _run_proxy_mode(monkeypatch, "synthetic-large", pending)
    assert "requested_model" not in pending.fields


def test_record_requested_model_never_raises(monkeypatch):
    def broken():
        raise RuntimeError("database unavailable")

    monkeypatch.setattr(main, "DBManager", broken)
    main._record_requested_model(7, "team-default", "synthetic-large")


def _db_with_session():
    db = DBManager.__new__(DBManager)
    db.session = MagicMock()
    db.session.execute.return_value.fetchone.return_value = SimpleNamespace(id=42)
    return db


def test_log_usage_inserts_requested_model_only_when_given(monkeypatch):
    monkeypatch.setattr(dbmanager_module, "text", lambda sql: sql)
    db = _db_with_session()
    db.log_usage(api_key_id=1, team_id=2, user_id=None, environment=None, log_level="NONE")
    statement, params = db.session.execute.call_args.args
    assert "requested_model" not in str(statement)
    assert "requested_model" not in params

    db = _db_with_session()
    db.get_log_id_by_request_id = MagicMock(return_value=None)
    assert (
        db.ensure_log_usage(
            api_key_id=1,
            team_id=2,
            user_id=None,
            environment=None,
            log_level="NONE",
            request_id="deferred",
            requested_model="team-default",
        )
        == 42
    )
    statement, params = db.session.execute.call_args.args
    assert "requested_model" in str(statement)
    assert params["requested_model"] == "team-default"


def test_update_log_entry_metrics_writes_requested_model(monkeypatch):
    monkeypatch.setattr(dbmanager_module, "text", lambda sql: sql)
    db = _db_with_session()
    db.update_log_entry_metrics(log_id=41, requested_model="team-default")
    statement, params = db.session.execute.call_args.args
    assert "requested_model = :requested_model" in str(statement)
    assert params["requested_model"] == "team-default"


async def test_list_models_advertises_the_alias_of_a_model_reached_only_through_an_alias_grant(monkeypatch):
    """The effective deployment view returns the alias target for an alias-only
    grant, so the listing shows the target and its alias like any granted model."""

    class AliasGrantDB:
        def __enter__(self):
            return self

        def __exit__(self, *args):
            return False

        def get_models_for_api_key(self, _api_key_id):
            return [{"id": 32, "name": "synthetic-large", "description": None, "aliases": ["team-default"]}]

    monkeypatch.setattr(user_facing_mod, "DBManager", AliasGrantDB)
    request = MagicMock()
    request.headers = {"authorization": "Bearer test-key"}
    with patch("logos.routers.user_facing.authenticate_api_key") as mock_auth:
        mock_auth.return_value = MagicMock(api_key_id=1, role="app_developer")
        response = await user_facing_mod.list_models(request)

    ids = [entry["id"] for entry in json.loads(response.body)["data"]]
    assert ids == ["synthetic-large", "team-default"]
