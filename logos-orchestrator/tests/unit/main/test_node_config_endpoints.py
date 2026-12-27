"""Admin and worker endpoints of the central node model configuration."""

from __future__ import annotations

import asyncio
import inspect
import json
from unittest.mock import MagicMock

import pytest
from fastapi import HTTPException

from logos.dbutils.dbrequest import (
    InternalNodeConfigInsightsRequest,
    InternalNodeConfigReplaceRequest,
    InternalNodeConfigRequest,
    LogosNodeConfigGetRequest,
    LogosNodeConfigImportRequest,
    LogosNodeConfigReplaceRequest,
    LogosNodeConfigRequest,
    NodeConfigEntry,
)
from logos.logosnode_registry import LogosNodeCommandError, LogosNodeCommandRejectedError, LogosNodeOfflineError
from logos.node_config import SYNC_NODE_CONFIG_ACTION, VALIDATE_NODE_CONFIG_ACTION
from logos.routers import internal as internal_mod
from logos.routers import logosnode as logosnode_mod

_STORED = {
    "revision": 3,
    "yaml_imported": True,
    "entries": [{"model_name": "org/a", "capability": {}, "overrides": {}}],
}


class _FakeSession:
    def __init__(self):
        self.commits = 0
        self.rollbacks = 0

    def commit(self):
        self.commits += 1

    def rollback(self):
        self.rollbacks += 1


class _FakeDB:
    def __init__(self, *, provider_exists=True, new_revision=4, claim=True, known_users=(42,)):
        self.session = _FakeSession()
        self.provider_exists = provider_exists
        self.new_revision = new_revision
        self.claim = claim
        self.known_users = set(known_users)
        self.replaced: list = []
        self.locked: list = []
        self.checked_keys: list = []

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False

    def get_provider(self, provider_id):
        return {"id": provider_id} if self.provider_exists else None

    def get_node_config(self, provider_id):
        return dict(_STORED)

    def lock_node_config_states(self, provider_id, model_names):
        self.locked.append((provider_id, list(model_names)))

    def other_node_entries(self, model_names, exclude_provider_id):
        return []

    def update_node_entries(self, entries, updated_by):
        return []

    def replace_node_config(self, provider_id, entries, expected_revision, updated_by, source):
        self.replaced.append((provider_id, entries, expected_revision, updated_by, source))
        return self.new_revision

    def claim_yaml_import(self, provider_id):
        return self.claim

    def get_user_by_api_key(self, key):
        return {"id": 42}

    def user_exists(self, user_id):
        return user_id in self.known_users


class _FakeRegistry:
    def __init__(self, actions=(SYNC_NODE_CONFIG_ACTION, VALIDATE_NODE_CONFIG_ACTION), fail=False, connected=True):
        self.actions = set(actions)
        self.fail = fail
        self.connected = connected
        self.validate_error: Exception | None = None
        self.sent: list = []
        self.validated: list = []

    def peek_runtime_snapshot(self, provider_id):
        return {} if self.connected else None

    def calibrating_model(self, provider_id):
        return "org/a"

    def is_provider_online(self, provider_id):
        return self.connected

    async def inspect_runtime_snapshot(self, provider_id, *, refresh):
        assert not refresh
        return self.peek_runtime_snapshot(provider_id)

    def supports_action(self, provider_id, action):
        return action in self.actions

    async def send_command(self, provider_id, action, params=None, timeout_seconds=20):
        if action == VALIDATE_NODE_CONFIG_ACTION:
            if self.validate_error is not None:
                raise self.validate_error
            self.validated.append((provider_id, params))
            return {"ok": True, "errors": []}
        if self.fail:
            raise RuntimeError("socket closed")
        self.sent.append((provider_id, action, params))
        return {"ok": True}


@pytest.fixture
def env(monkeypatch):
    """Patch the database, the registry and the auth helpers of the router."""

    def _setup(db=None, registry=None):
        db = db or _FakeDB()
        registry = registry or _FakeRegistry()
        monkeypatch.setattr(logosnode_mod, "DBManager", lambda: db)
        monkeypatch.setattr(logosnode_mod._main, "_logosnode_registry", registry)
        monkeypatch.setattr(logosnode_mod, "_require_tls_request", lambda request: None)
        monkeypatch.setattr(logosnode_mod, "_logosnode_provider_for_key", lambda key: {"id": 5})
        monkeypatch.setattr(logosnode_mod, "_require_root_access", lambda key: db.checked_keys.append(key))
        monkeypatch.setattr(logosnode_mod, "require_logos_admin_key", lambda key, db_: db.checked_keys.append(key))
        monkeypatch.setattr(logosnode_mod, "_resolve_provider_name", lambda pid: f"gpu-{pid}")
        return db, registry

    return _setup


def _entry(name="org/a", capability=None, overrides=None):
    return NodeConfigEntry(model_name=name, capability=capability or {}, overrides=overrides or {})


def _body(response):
    return response.status_code, json.loads(response.body)


def test_a_worker_reads_the_stored_configuration_of_its_node(env):
    env()
    result = asyncio.run(logosnode_mod.logosnode_node_config(LogosNodeConfigRequest(shared_key="s"), request=None))
    assert result == _STORED


def test_the_first_import_stores_the_yaml_models_and_reports_conflicts(env):
    db, _ = env()
    data = LogosNodeConfigImportRequest(
        shared_key="s",
        entries=[_entry(" org/a ", {"tensor_parallel_size": 2}, {"tensor_parallel_size": 4})],
    )
    result = asyncio.run(logosnode_mod.logosnode_node_config_import(data, request=None))
    assert result["imported"] is True
    assert len(result["warnings"]) == 1
    provider_id, rows, expected, updated_by, source = db.replaced[0]
    assert (provider_id, expected, updated_by, source) == (5, 0, None, "yaml_import")
    assert rows[0]["model_name"] == "org/a"
    assert db.session.commits == 1


def test_a_worker_joining_takes_over_the_approval_another_worker_holds(env, monkeypatch):
    sha = "a" * 40
    approved = {
        "model_name": "org/a",
        "provider_id": 9,
        "capability": {},
        "overrides": {"extra_args": ["--trust-remote-code", f"--revision={sha}", f"--code-revision={sha}"]},
    }
    db, _ = env()
    db.other_node_entries = lambda model_names, exclude_provider_id: [approved]
    lifted = []

    async def approve(provider_id, rows):
        lifted.append((provider_id, [row["model_name"] for row in rows]))

    monkeypatch.setattr(logosnode_mod, "_approve_remote_code", approve)
    data = LogosNodeConfigImportRequest(shared_key="s", entries=[_entry("org/a"), _entry("org/b")])

    result = asyncio.run(logosnode_mod.logosnode_node_config_import(data, request=None))

    assert result["imported"] is True
    stored = db.replaced[0][1]
    assert stored[0]["overrides"]["extra_args"] == approved["overrides"]["extra_args"]
    assert "extra_args" not in stored[1]["overrides"]
    # The states of both workers are locked before the first one is claimed, then the approval is lifted.
    assert db.locked == [(5, ["org/a", "org/b"])]
    assert lifted == [(5, ["org/a"])]


def test_a_later_import_changes_nothing(env):
    db, _ = env(_FakeDB(claim=False))
    data = LogosNodeConfigImportRequest(shared_key="s", entries=[_entry()])
    result = asyncio.run(logosnode_mod.logosnode_node_config_import(data, request=None))
    assert result == {"imported": False, "warnings": []}
    assert db.replaced == []
    assert db.session.rollbacks == 1


def test_an_import_with_repeated_names_is_rejected(env):
    db, _ = env()
    data = LogosNodeConfigImportRequest(shared_key="s", entries=[_entry("org/a"), _entry("org/a ")])
    status, body = _body(asyncio.run(logosnode_mod.logosnode_node_config_import(data, request=None)))
    assert status == 400
    assert "listed twice" in body["error"]
    assert db.replaced == []


def test_an_admin_reads_a_nodes_configuration(env):
    db, _ = env()
    result = asyncio.run(
        logosnode_mod.logosnode_node_config_get(LogosNodeConfigGetRequest(logos_key="k", provider_id=7))
    )
    assert result == {"provider_id": 7, **_STORED}
    assert db.checked_keys == ["k"]


def test_reading_an_unknown_node_answers_404(env):
    env(_FakeDB(provider_exists=False))
    response = asyncio.run(
        logosnode_mod.logosnode_node_config_get(LogosNodeConfigGetRequest(logos_key="k", provider_id=7))
    )
    assert response.status_code == 404


def _replace(entries=None, expected_revision=3):
    data = LogosNodeConfigReplaceRequest(
        logos_key="k",
        provider_id=7,
        expected_revision=expected_revision,
        entries=[_entry()] if entries is None else entries,
    )
    return asyncio.run(logosnode_mod.logosnode_node_config_replace(data))


def test_a_saved_configuration_is_stored_and_pushed_to_the_worker(env):
    db, registry = env()
    assert _replace() == {"provider_id": 7, "config_revision": 4}
    assert db.replaced[0][3:] == (42, "ui")
    assert db.session.commits == 1
    assert registry.sent == [(7, SYNC_NODE_CONFIG_ACTION, _STORED)]


def test_a_save_keeps_the_form_of_numbers_that_did_not_change(env, monkeypatch):
    db, registry = env()
    stored = {
        "revision": 3,
        "yaml_imported": True,
        "entries": [{"model_name": "org/a", "capability": {"min_context_fraction": 1.0}, "overrides": {}}],
    }
    monkeypatch.setattr(db, "get_node_config", lambda provider_id: dict(stored))

    _replace([_entry(capability={"min_context_fraction": 1}, overrides={"max_num_seqs": 8})])

    saved = db.replaced[0][1][0]
    assert repr(saved["capability"]["min_context_fraction"]) == "1.0"
    assert saved["overrides"] == {"max_num_seqs": 8}
    checked = registry.validated[0][1]["entries"][0]
    assert repr(checked["capability"]["min_context_fraction"]) == "1.0"


def test_an_invalid_configuration_is_rejected_before_anything_is_written(env):
    db, _ = env()
    status, body = _body(_replace([_entry(capability={"tensor_parallel_size": 0})]))
    assert status == 400
    assert "tensor_parallel_size" in body["error"]
    assert db.replaced == []


def test_saving_for_an_unknown_node_answers_404(env):
    db, _ = env(_FakeDB(provider_exists=False))
    assert _replace().status_code == 404
    assert db.replaced == []


def test_an_outdated_revision_answers_409_with_the_current_one(env):
    db, registry = env(_FakeDB(new_revision=None))
    status, body = _body(_replace(expected_revision=1))
    assert status == 409
    assert "revision 3" in body["error"]
    assert db.session.rollbacks == 1
    assert registry.sent == []


def test_a_worker_without_the_sync_action_is_not_sent_the_configuration(env):
    _, registry = env(registry=_FakeRegistry(actions={VALIDATE_NODE_CONFIG_ACTION}))
    assert _replace()["config_revision"] == 4
    assert registry.sent == []


def test_a_failed_push_still_answers_with_the_saved_revision(env):
    env(registry=_FakeRegistry(fail=True))
    assert _replace()["config_revision"] == 4


def test_the_worker_validates_the_models_before_they_are_stored(env):
    db, registry = env()
    _replace([_entry("org/a", {"tensor_parallel_size": 2}, {"quantization": "awq"})])
    ((provider_id, params),) = registry.validated
    assert provider_id == 7
    assert params == {
        "entries": [
            {"model_name": "org/a", "capability": {"tensor_parallel_size": 2}, "overrides": {"quantization": "awq"}}
        ]
    }
    assert len(db.replaced) == 1


def test_what_the_worker_refuses_is_not_stored(env):
    # The registry raises a refusal instead of returning ok=False.
    db, registry = env()
    registry.validate_error = LogosNodeCommandRejectedError(
        "org/a: dtype: bad; org/b: x: bad", ["org/a: dtype: bad", "org/b: x: bad"]
    )
    status, body = _body(_replace([_entry("org/a"), _entry("org/b")]))
    assert status == 400
    assert body["error"] == "org/a: dtype: bad; org/b: x: bad"
    assert body["errors"] == [
        {"model": "org/a", "key": "dtype", "message": "bad", "suggestion": None},
        {"model": "org/b", "key": "x", "message": "bad", "suggestion": None},
    ]
    assert db.replaced == []


def test_a_worker_that_sends_its_refusal_joined_is_still_split(env):
    _, registry = env()
    registry.validate_error = LogosNodeCommandRejectedError("org/a: dtype: bad; org/a: x: bad")
    status, body = _body(_replace([_entry("org/a")]))
    assert status == 400
    assert [item["key"] for item in body["errors"]] == ["dtype", "x"]


def test_a_misspelled_key_comes_back_with_its_suggestion_as_a_field_error(env):
    _, registry = env()
    registry.validate_error = LogosNodeCommandRejectedError(
        "org/a: max_modell_len: unknown setting (did you mean max_model_len?)"
    )
    _, body = _body(_replace())
    assert body["errors"] == [
        {"model": "org/a", "key": "max_modell_len", "message": "unknown setting", "suggestion": "max_model_len"}
    ]


def test_the_orchestrators_own_rejection_lists_its_problems_too(env):
    env()
    status, body = _body(_replace([_entry("org/a", {"tensor_parallel_size": 0})]))
    assert status == 400
    assert body["errors"][0]["model"] == "org/a" and "tensor_parallel_size" in body["errors"][0]["message"]


def test_custom_code_without_a_full_commit_hash_is_refused_and_not_stored(env):
    db, _ = env()
    for args in (["--trust-remote-code"], ["--trust-remote-code", "--revision=main"]):
        status, body = _body(_replace([_entry("org/a", overrides={"extra_args": args})]))
        assert status == 400
        assert body["errors"][0]["model"] == "org/a" and body["errors"][0]["key"] == "extra_args"
    assert db.replaced == []


def test_custom_code_pinned_to_a_full_commit_hash_is_stored(env, monkeypatch):
    db, _ = env()

    async def _nothing(*args, **kwargs):
        return None

    monkeypatch.setattr(logosnode_mod, "clear_unsupported_in_db", lambda *args: None)
    monkeypatch.setattr(logosnode_mod, "resolve_notifications", _nothing)
    args = ["--trust-remote-code", "--revision", "a" * 40, f"--code-revision={'a' * 40}"]
    assert _replace([_entry("org/a", overrides={"extra_args": args})]) == {"provider_id": 7, "config_revision": 4}
    assert len(db.replaced) == 1
    # The save and the spread to the other workers run in one transaction, after the states are locked.
    assert db.locked == [(7, ["org/a"])]
    assert db.session.commits == 1


def test_custom_code_without_its_own_code_revision_is_refused(env):
    db, _ = env()
    args = ["--trust-remote-code", f"--revision={'a' * 40}"]
    status, body = _body(_replace([_entry("org/a", overrides={"extra_args": args})]))
    assert status == 400 and "--code-revision" in body["error"]
    assert db.replaced == []


def test_a_configuration_stored_before_the_pin_rule_does_not_block_an_unrelated_edit(env, monkeypatch):
    legacy = {
        "model_name": "org/a",
        "capability": {},
        "overrides": {"extra_args": ["--trust-remote-code"]},
    }
    db, _ = env()
    db.get_node_config = lambda provider_id: {**_STORED, "entries": [legacy]}
    monkeypatch.setattr(logosnode_mod, "clear_unsupported_in_db", lambda *args: None)

    async def _nothing(*args, **kwargs):
        return None

    monkeypatch.setattr(logosnode_mod, "resolve_notifications", _nothing)
    unchanged = _entry("org/a", overrides={"extra_args": ["--trust-remote-code"]})
    other = _entry("org/b", {"tensor_parallel_size": 2})

    assert _replace([unchanged, other]) == {"provider_id": 7, "config_revision": 4}
    # Changing the arguments of that model is held to the rule again.
    status, _ = _body(_replace([_entry("org/a", overrides={"extra_args": ["--trust-remote-code", "--x"]})]))
    assert status == 400


def test_a_save_whose_approval_changed_elsewhere_meanwhile_is_not_stored(env, monkeypatch):
    approved = {
        "model_name": "org/b",
        "capability": {},
        "overrides": {"extra_args": ["--trust-remote-code", f"--revision={'a' * 40}", f"--code-revision={'a' * 40}"]},
    }
    db, _ = env()
    # The carry before the save saw no approval of org/b elsewhere; under the locks another worker holds one.
    seen = iter([[], [{**approved, "provider_id": 9}]])
    db.other_node_entries = lambda model_names, exclude_provider_id: next(seen)

    status, body = _body(_replace([_entry("org/a"), _entry("org/b")]))

    assert status == 409 and "changed meanwhile" in body["error"]
    assert db.session.rollbacks == 1 and db.session.commits == 0


def test_an_approval_copied_before_the_validation_and_revoked_meanwhile_is_not_saved_again(env, monkeypatch):
    approved = {
        "model_name": "org/b",
        "capability": {},
        "overrides": {"extra_args": ["--trust-remote-code", f"--revision={'a' * 40}", f"--code-revision={'a' * 40}"]},
    }
    db, _ = env()
    # Before the validation another worker holds the approval, and the save copies it; under the locks it is gone.
    seen = iter([[{**approved, "provider_id": 9}], []])
    db.other_node_entries = lambda model_names, exclude_provider_id: next(seen)

    status, body = _body(_replace([_entry("org/b")]))

    assert status == 409 and "changed meanwhile" in body["error"]
    assert db.session.commits == 0


def test_an_offline_worker_cannot_validate_so_nothing_is_stored(env):
    db, _ = env(registry=_FakeRegistry(connected=False))
    status, body = _body(_replace())
    assert (status, body["error"]) == (503, "Worker not connected")
    assert db.replaced == []


def test_a_worker_that_drops_out_meanwhile_answers_503(env):
    db, registry = env()
    registry.validate_error = LogosNodeOfflineError("gone")
    assert _replace().status_code == 503
    assert db.replaced == []


def test_a_worker_that_cannot_answer_the_validation_answers_502(env):
    db, registry = env()
    registry.validate_error = LogosNodeCommandError("timed out")
    status, body = _body(_replace())
    assert status == 502 and "timed out" in body["error"]
    assert db.replaced == []


def test_an_old_worker_without_validation_is_refused_with_a_hint(env):
    db, _ = env(registry=_FakeRegistry(actions={SYNC_NODE_CONFIG_ACTION}))
    status, body = _body(_replace())
    assert status == 409 and "update" in body["error"]
    assert db.replaced == []


def test_the_unknown_node_is_reported_before_any_worker_is_asked(env):
    _, registry = env(_FakeDB(provider_exists=False))
    assert _replace().status_code == 404
    assert registry.validated == []


def test_clearing_a_nodes_models_needs_no_worker(env):
    db, registry = env(registry=_FakeRegistry(connected=False))
    assert _replace(entries=[], expected_revision=3)["config_revision"] == 4
    assert registry.validated == []
    assert db.replaced[0][1] == []


def test_a_status_after_a_live_edit_hands_the_new_keys_to_the_profile_sync():
    report = {
        "calibration_key_hashes": {"org/a": "K2", "bad": 3},
        "slice_gpu_counts": {"org/a": 2},
        "config_fingerprints": {"org/a": "F-8G"},
    }

    assert logosnode_mod._key_report_of({"key_report": report}) == {  # noqa: SLF001
        "calibration_key_hashes": {"org/a": "K2"},
        "slice_gpu_counts": {"org/a": 2},
        "config_fingerprints": {"org/a": "F-8G"},
    }
    assert logosnode_mod._key_report_of({"runtime": {}}) is None  # noqa: SLF001
    assert logosnode_mod._key_report_of({"key_report": "x"}) is None  # noqa: SLF001
    source = inspect.getsource(logosnode_mod.logosnode_session)
    assert (
        "_key_report_of(payload)" in source and "profile_sync.schedule_push(ticket.provider_id, **reported)" in source
    )


def test_a_hello_schedules_the_configuration_push(env):
    _, registry = env()

    async def _run():
        logosnode_mod._schedule_node_config_push(7)
        await asyncio.gather(*list(logosnode_mod._main._background_tasks))

    asyncio.run(_run())
    assert registry.sent == [(7, SYNC_NODE_CONFIG_ACTION, _STORED)]
    assert "_schedule_node_config_push(ticket.provider_id)" in inspect.getsource(logosnode_mod.logosnode_session)


@pytest.fixture
def internal(env, monkeypatch):
    """The same patches, with the internal secret check passed."""
    monkeypatch.setattr(internal_mod, "_require_internal_secret", lambda request, **_: None)
    return env


def _internal_replace(entries=None, expected_revision=3, user_id=42):
    data = InternalNodeConfigReplaceRequest(
        provider_id=7,
        user_id=user_id,
        expected_revision=expected_revision,
        entries=[_entry()] if entries is None else entries,
    )
    return asyncio.run(internal_mod.internal_logosnode_node_config_replace(data, request=None))


def test_the_internal_read_answers_what_the_admin_read_does(internal):
    internal()
    result = asyncio.run(
        internal_mod.internal_logosnode_node_config_get(InternalNodeConfigRequest(provider_id=7), request=None)
    )
    assert result == {"provider_id": 7, **_STORED}


def test_the_internal_read_of_an_unknown_node_answers_404(internal):
    internal(_FakeDB(provider_exists=False))
    response = asyncio.run(
        internal_mod.internal_logosnode_node_config_get(InternalNodeConfigRequest(provider_id=7), request=None)
    )
    assert response.status_code == 404


def test_the_internal_save_stores_the_user_from_the_token_and_pushes(internal):
    db, registry = internal()
    assert _internal_replace(user_id=42) == {"provider_id": 7, "config_revision": 4}
    assert db.replaced[0][3] == 42
    assert [action for _, action, _ in registry.sent] == [SYNC_NODE_CONFIG_ACTION]
    assert len(registry.validated) == 1


def test_a_user_the_database_does_not_know_is_stored_as_no_author(internal):
    db, _ = internal()
    _internal_replace(user_id=999)
    assert db.replaced[0][3] is None


def test_the_internal_save_without_a_user_stores_no_author(internal):
    db, _ = internal()
    _internal_replace(user_id=None)
    assert db.replaced[0][3] is None


def test_the_internal_save_answers_like_the_admin_one(internal):
    db, registry = internal(_FakeDB(new_revision=None))
    status, body = _body(_internal_replace())
    assert status == 409 and "revision 3" in body["error"]
    registry.validation_error = None
    status, body = _body(_internal_replace(entries=[_entry("org/a"), _entry("org/a")]))
    assert status == 400
    assert db.replaced == [(7, [dict(model_name="org/a", capability={}, overrides={})], 3, 42, "ui")]


def test_the_internal_endpoints_need_the_internal_secret(env):
    env()
    with pytest.raises(HTTPException) as caught:
        asyncio.run(
            internal_mod.internal_logosnode_node_config_get(
                InternalNodeConfigRequest(provider_id=7), request=MagicMock()
            )
        )
    assert caught.value.status_code == 403


def _snapshot(models=("org/a",)):
    return {"capabilities_models": list(models), "configured_models": [], "runtime": {"devices": {"devices": []}}}


def test_the_insights_gather_profiles_benchmarks_and_the_live_worker(internal, monkeypatch):
    db, registry = internal()
    monkeypatch.setattr(internal_mod, "DBManager", lambda: db)
    db.get_node_config_sources = lambda pid: {"org/a": "ui"}
    db.get_central_model_profiles = lambda pid: [
        {
            "model_name": "org/a",
            "profile": {"residency_source": "calibrated", "base_residency_mb": 1.0},
            "sync_revision": 1,
            "calibration_key_hash": "k",
            "cal_id": 9,
            "cal_key_hash": "k",
            "cal_source_provider_id": 7,
            "cal_invalidated_at": None,
            "cal_calibrated_at": None,
        }
    ]
    db.get_model_provider_pairs = lambda pid: {"org/a": 11}
    db.get_catalog_model_ids = lambda names: {"org/a": 5}
    db.get_benchmark_runs = lambda ids: {2: {"serving": {"tensor_parallel_size": 2}, "recorded_at": "t"}}
    registry.peek_runtime_snapshot = lambda pid: _snapshot()
    monkeypatch.setattr(
        internal_mod.nightly_store,
        "selection_summaries",
        lambda pairs: {
            pair: {
                "best_observed": {"benchmark_id": 2, "throughput": 5.0},
                "best_eligible": None,
                "comparisons": [],
            }
            for pair in pairs
        },
    )
    monkeypatch.setattr(internal_mod.nightly_store, "calibration_claims", lambda: [{"provider_id": 7}])
    monkeypatch.setattr(internal_mod, "extract_serving_configuration", lambda snapshot, model: {"max_model_len": 1})

    result = asyncio.run(
        internal_mod.internal_logosnode_node_config_insights(
            InternalNodeConfigInsightsRequest(provider_id=7), request=None
        )
    )

    (model,) = result["models"]
    assert model["model_name"] == "org/a" and model["source"] == "ui" and model["calibrating"] is True
    assert result["worker"]["calibrating"] is True
    assert model["calibration"]["status"] == "calibrated"
    assert model["benchmark"]["best_observed"]["settings"] == {"tensor_parallel_size": 2}
    assert model["benchmark"]["current"] == {"max_model_len": 1}
    assert result["worker"]["supports_actions"] == {SYNC_NODE_CONFIG_ACTION: True, VALIDATE_NODE_CONFIG_ACTION: True}


def test_the_insights_of_an_unknown_node_answer_404(internal):
    internal(_FakeDB(provider_exists=False))
    response = asyncio.run(
        internal_mod.internal_logosnode_node_config_insights(
            InternalNodeConfigInsightsRequest(provider_id=7), request=None
        )
    )
    assert response.status_code == 404
