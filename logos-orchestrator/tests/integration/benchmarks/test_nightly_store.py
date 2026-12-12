"""Run against an explicitly supplied disposable PostgreSQL database."""

import copy
import os
import uuid
from datetime import date, datetime, time
from pathlib import Path
from xml.etree import ElementTree

import pytest
from sqlalchemy import bindparam, create_engine, text
from sqlalchemy.orm import Session

from logos.benchmarks import nightly_store as store
from logos.benchmarks.configuration import NGRAM_CONFIG
from logos.benchmarks.nightly import CAPACITY_WAITING
from logos.benchmarks.optimization import SELECTION_POLICY
from logos.maintenance_window import MaintenanceWindow

pytestmark = pytest.mark.integration


@pytest.fixture
def database(monkeypatch):
    url = os.getenv("NIGHTLY_TEST_DB_URL")
    if not url:
        pytest.skip("Set NIGHTLY_TEST_DB_URL to an isolated PostgreSQL test database")
    schema = "nightly_test_" + uuid.uuid4().hex
    admin = create_engine(url)
    with admin.begin() as connection:
        connection.execute(text(f"CREATE SCHEMA {schema}"))
    engine = create_engine(url, connect_args={"options": f"-csearch_path={schema}"})
    migration = Path(
        os.getenv("NIGHTLY_SCHEMA_FILE")
        or (
            Path(__file__).resolve().parents[4]
            / "logos-webservice/src/main/resources/liquibase/changelog/065_nightly_benchmarks.xml"
        )
    )
    tree = ElementTree.parse(migration)
    with engine.begin() as connection:
        connection.execute(text("CREATE TABLE providers (id integer PRIMARY KEY, name text)"))
        connection.execute(text("CREATE TABLE models (id integer PRIMARY KEY, name text)"))
        connection.execute(text("INSERT INTO providers VALUES (1, 'worker-a'), (2, 'worker-b')"))
        connection.execute(text("INSERT INTO models VALUES (11, 'model-a')"))
        connection.execute(
            text("CREATE TABLE model_provider (id integer PRIMARY KEY, provider_id integer, model_id integer)")
        )
        connection.execute(text("INSERT INTO model_provider VALUES (31, 1, 11), (32, NULL, NULL)"))
        connection.execute(
            text(
                "CREATE TABLE jobs(id integer PRIMARY KEY, environment text, status text, "
                "created_at timestamptz DEFAULT CURRENT_TIMESTAMP, "
                "updated_at timestamptz DEFAULT CURRENT_TIMESTAMP, result_payload jsonb, "
                "request_payload jsonb, error_message text)"
            )
        )

        for sql in tree.findall("{*}changeSet/{*}sql"):
            connection.execute(text(sql.text))
        connection.execute(text("CREATE TABLE notifications(id integer PRIMARY KEY)"))
        connection.execute(text("CREATE TABLE users(id integer PRIMARY KEY, username text)"))
        connection.execute(
            text(
                "CREATE TABLE log_entry(id integer PRIMARY KEY, model_id integer, privacy_level text, "
                "result_status text, environment text, input_payload jsonb, user_id integer, "
                "timestamp_request timestamptz, timestamp_response timestamptz)"
            )
        )
        connection.execute(
            text(
                "CREATE TABLE model_provider_benchmarks(id integer PRIMARY KEY, configuration jsonb, "
                "metrics jsonb, sample_size integer, model_provider_id integer DEFAULT 31)"
            )
        )
        workloads_migration = migration.with_name("068_benchmark_request_workloads.xml")
        for sql in ElementTree.parse(workloads_migration).findall("{*}changeSet/{*}sql"):
            connection.execute(text(sql.text))
        for sql in ElementTree.parse(migration.with_name("084_benchmark_workload_size.xml")).findall(
            "{*}changeSet/{*}sql"
        ):
            connection.execute(text(sql.text))
        for sql in ElementTree.parse(migration.with_name("069_nightly_request_sources.xml")).findall(
            "{*}changeSet/{*}sql"
        ):
            connection.execute(text(sql.text))
        for name in (
            "100_nightly_rotation_window.xml",
            "101_nightly_window_revision.xml",
            "123_global_maintenance_window.xml",
            "141_automatic_benchmark_request_sample_size.xml",
            "144_notification_outbox.xml",
        ):
            for sql in ElementTree.parse(migration.with_name(name)).findall("{*}changeSet/{*}sql"):
                connection.execute(text(sql.text))

    class Database(store.DBManager):
        def __enter__(self):
            self.session = Session(engine)
            return self

    from importlib import import_module

    monkeypatch.setattr(import_module("logos.maintenance_window"), "DBManager", Database)
    monkeypatch.setattr(store, "DBManager", Database)
    monkeypatch.setattr(import_module("logos.notifications.outbox"), "DBManager", Database)
    monkeypatch.setattr(store, "_init_engine", lambda: engine)
    from logos.benchmarks import recent_requests

    monkeypatch.setattr(recent_requests, "DBManager", Database)
    yield engine, Database
    engine.dispose()
    with admin.begin() as connection:
        connection.execute(text(f"DROP SCHEMA {schema} CASCADE"))
    admin.dispose()


def test_global_window_applies_to_existing_and_new_pairs_and_rejects_a_stale_editor(database):
    default = MaintenanceWindow.from_env()
    custom = MaintenanceWindow(time(11, 15), time(13), default.timezone)
    stale = MaintenanceWindow(time(12), time(14), default.timezone)
    store.set_enabled(31, enabled=True, expected=False)

    assert store.set_window(custom, default)
    assert not store.set_window(stale, default)
    row = store.status(31)
    assert row["enabled"]
    assert MaintenanceWindow.current() == custom
    store.set_enabled(32, enabled=True, expected=False)
    assert not store.claim(32, date(2026, 11, 25), window=default)
    assert store.claim(32, date(2026, 11, 25), window=custom)
    assert not store.claim(31, date(2026, 11, 25), window=default)
    assert store.claim(31, date(2026, 11, 25), window=custom)


def test_calibration_reads_window_edits_without_restarting(database, monkeypatch):
    from importlib import import_module

    calibration = import_module("logos.capacity.calibration_orchestrator")
    now = datetime.fromisoformat("2026-11-25T13:15:00+01:00")

    class Clock(datetime):
        @classmethod
        def now(cls, tz=None):
            return now.astimezone(tz)

    monkeypatch.setattr(calibration, "datetime", Clock)
    service = calibration.CalibrationOrchestrator(registry=None, facade=None)
    default = MaintenanceWindow.from_env()
    afternoon = MaintenanceWindow(time(13), time(14), default.timezone)
    assert not service._is_in_window()
    assert store.set_window(afternoon, default)
    assert service._is_in_window()
    assert store.set_window(default, afternoon)
    assert not service._is_in_window()


def test_active_nightly_trial_is_scoped_to_its_live_job_and_preserves_the_round_baseline(database):
    import json

    engine, _ = database
    store.set_enabled(31, enabled=True, expected=False)
    assert store.claim(31, date(2026, 11, 25))
    recovery = {
        "provider_id": 1,
        "vllm_config": {
            "max_num_seqs": 5,
            "extra_args": ["--max-num-batched-tokens", "2560", "--token=do-not-return"],
            "kv_cache_dtype": "fp8_e4m3",
            "enable_prefix_caching": True,
        },
    }
    job = {
        "nightly": True,
        "model_provider_id": 31,
        "provider_id": 1,
        "provider_session_id": "worker-session",
        "serving_overrides": {
            "max_num_seqs": 2,
            "max_num_batched_tokens": 2560,
            "kv_cache_dtype": "fp8",
            "enable_prefix_caching": False,
            "speculative_config": NGRAM_CONFIG,
            "hf_overrides": {"token": "do-not-return"},
        },
    }
    with engine.begin() as connection:
        connection.execute(
            text(
                "INSERT INTO jobs (id, environment, status, request_payload) "
                "VALUES (41, 'model-provider-benchmark', 'running', CAST(:payload AS jsonb))"
            ),
            {"payload": json.dumps(job)},
        )
    store.save(31, "running", [], recovery)
    assert store.active_trial(31, 1, 41, "worker-session") == {"baseline_id": None, "changes": []}
    store.save(31, "running", [{"configuration": 1, "status": "success", "benchmark_id": 71}], recovery)
    assert store.active_trial(31, 1, 41, "worker-session") == {
        "baseline_id": 71,
        "changes": [
            {"parameter": "max_num_seqs", "before": 5, "after": 2},
            {"parameter": "enable_prefix_caching", "before": True, "after": False},
            {"parameter": "speculative_config", "before": "Off", "after": "N-gram · 3 draft tokens"},
        ],
    }
    assert store.active_trial(31, 1, 41, "old-session") is None
    assert store.active_trial(32, 1, 41, "worker-session") is None
    assert store.active_trial(31, 2, 41, "worker-session") is None
    store.fence_recovery_jobs([41])
    assert store.active_trial(31, 1, 41, "worker-session") is None


def test_moving_the_window_can_run_the_same_pair_again_without_spending_another_daily_slot(database):
    default = MaintenanceWindow.from_env()
    afternoon = MaintenanceWindow(time(13, 10), time(13, 30), default.timezone)
    day = date(2026, 11, 25)
    store.set_enabled(31, enabled=True, expected=False)
    assert store.claim(31, day, window=default)
    store.finish(31, "failed", [], None)
    assert not store.claim(31, day, window=default)
    assert store.set_window(default, default)
    assert not store.claim(31, day, window=default)

    assert store.set_window(afternoon, default)
    assert store.claim(31, day, window=afternoon)
    store.finish(31, "completed", [], None)
    assert not store.claim(31, day, window=afternoon)
    assert store.set_window(default, afternoon)
    assert store.claim(31, day, window=default)
    assert store.claimed_today(day) == 1


def test_frozen_inputs_survive_log_deletion_and_selection_is_compare_and_set(database, monkeypatch):
    import importlib

    from logos.benchmarks import workloads

    dbmodule = importlib.import_module("logos.dbutils.dbmanager")

    engine, Database = database
    monkeypatch.setattr(dbmodule, "DBManager", Database)
    with engine.begin() as connection:
        connection.execute(
            text(
                "INSERT INTO log_entry(id, model_id, privacy_level, result_status, environment, input_payload) "
                "VALUES (7, 11, 'FULL', 'success', '', "
                '\'{"messages":[{"role":"user","content":"Synthetic prompt"}]}\')'
            )
        )
    created = workloads.create([7], "Trial", "synthetic")
    assert created["created_at"]
    assert workloads.create([7], "Same inputs, another name", "synthetic") == created
    store.set_enabled(31, False, False, created["id"], None)
    with pytest.raises(ValueError):
        store.set_enabled(31, False, False, None, None)
    with engine.begin() as connection:
        connection.execute(text("DELETE FROM log_entry WHERE id = 7"))
    assert workloads.load(created["id"], 11)["requests"][0]["body"]["messages"][0]["content"] == "Synthetic prompt"
    with pytest.raises(ValueError):
        workloads.create([7], "Missing", "synthetic")
    assert store.status(31)["workload_id"] == created["id"]


def test_recent_workload_window_filters_and_freezes_hundreds_of_inputs(database, monkeypatch):
    from importlib import import_module

    from logos.benchmarks import workloads
    from logos.benchmarks.configuration import BenchmarkRunSettings
    from logos.dbutils.dbrequest import InternalBenchmarkRequest

    engine, database_type = database
    monkeypatch.setattr(import_module("logos.dbutils.dbmanager"), "DBManager", database_type)
    target = {"model_id": 11, "model_name": "model-a"}
    with engine.begin() as connection:
        connection.execute(text("""
            INSERT INTO log_entry(id, model_id, privacy_level, result_status, input_payload,
                                  timestamp_request, timestamp_response)
            SELECT n, 11, 'FULL', 'success',
                   '{"messages":[{"role":"user","content":"demo"}],"user":"private","headers":{"x":"private"}}'::jsonb,
                   now() - interval '2 days', now() - interval '2 days'
            FROM generate_series(1,510) n
        """))
        connection.execute(text("UPDATE log_entry SET privacy_level='BASIC' WHERE id=510"))
        connection.execute(text("UPDATE log_entry SET result_status='failure' WHERE id=509"))
        connection.execute(text("UPDATE log_entry SET environment='model-provider-benchmark' WHERE id=508"))
        connection.execute(text("UPDATE log_entry SET model_id=12 WHERE id=507"))
        connection.execute(text("UPDATE log_entry SET input_payload='{}'::jsonb WHERE id=506"))
        connection.execute(text("UPDATE log_entry SET timestamp_response=now() + interval '1 day' WHERE id=505"))
    with pytest.raises(ValueError, match="No replayable"):
        workloads.create_recent(target, 1)
    created = workloads.create_recent(target, 3)
    assert created["request_count"] == 500 and "requests" not in created
    assert workloads.create_recent(target, 3) == created
    # A low-traffic model can need logs older than the longest time window.
    with engine.begin() as connection:
        connection.execute(text("UPDATE log_entry SET timestamp_request = timestamp_request - interval '8 days'"))
        connection.execute(
            text(
                "UPDATE log_entry SET timestamp_request = now() - interval '1 hour', "
                "timestamp_response = now() WHERE id=1"
            )
        )
    latest = workloads.create_recent(target)
    assert latest["request_count"] == 100 and latest["provenance"] == "production"
    assert workloads.create_recent(target) == latest
    selected_ids = [row["source_log_id"] for row in workloads.load(latest["id"], 11)["requests"]]
    assert selected_ids == [1, *range(504, 405, -1)]
    partial = workloads.create_recent(target, 7)
    assert partial["request_count"] == 1
    for settings in [BenchmarkRunSettings, InternalBenchmarkRequest]:
        args = {"model_provider_id": 31} if settings == InternalBenchmarkRequest else {}
        assert settings(samples=500, workload_id=created["id"], **args).samples == 500
        with pytest.raises(ValueError):
            settings(samples=101, **args)
    with engine.begin() as connection:
        connection.execute(text("DELETE FROM log_entry"))
    saved = workloads.load(created["id"], 11)["requests"]
    assert [row["source_log_id"] for row in saved] == list(range(504, 4, -1))
    assert saved[0]["body"] == {"messages": [{"role": "user", "content": "demo"}]}


def test_recent_workload_endpoint_uses_logged_inputs_when_only_the_pair_is_given(database, monkeypatch):
    from importlib import import_module

    from fastapi import FastAPI
    from fastapi.testclient import TestClient

    router = import_module("logos.routers.nightly_benchmarks")
    engine, database_type = database
    monkeypatch.setattr(import_module("logos.dbutils.dbmanager"), "DBManager", database_type)
    monkeypatch.setattr(import_module("logos.routers.internal"), "_INTERNAL_SECRET", "test-only")
    monkeypatch.setattr(router, "target_for", {31: {"model_id": 11, "model_name": "model-a"}}.__getitem__)
    app = FastAPI()
    app.include_router(router.router)
    path = "/internal/model_benchmarks/nightly/workloads"
    with TestClient(app) as client:
        assert client.post(path, json={"model_provider_id": 31}).status_code == 401
        client.headers["Authorization"] = "Bearer test-only"
        assert client.post(path, json={"model_provider_id": 31}).status_code == 400
        with engine.begin() as connection:
            connection.execute(text("""
                INSERT INTO log_entry(id, model_id, privacy_level, result_status, input_payload,
                                      timestamp_request, timestamp_response)
                VALUES (1, 11, 'FULL', 'success', '{"messages":[{"role":"user","content":"test"}]}',
                        now() - interval '1 month', now() - interval '1 month')
            """))
        result = client.post(path, json={"model_provider_id": 31})
        assert result.status_code == 200
        assert result.json()["provenance"] == "production" and result.json()["request_count"] == 1
        assert "requests" not in result.json()
        assert client.post(path, json={"model_provider_id": 31, "lookback_days": 3}).status_code == 400


async def test_completion_event_survives_failed_delivery_and_deduplicates_finish(database, monkeypatch):
    from importlib import import_module
    from unittest.mock import MagicMock

    notifications = import_module("logos.notifications")

    engine, _ = database
    store.set_enabled(31, True, False)
    store.claim(31, date(2026, 10, 28))
    store.finish(31, "completed", [])
    store.finish(31, "completed", [])
    delivery = MagicMock(side_effect=[False, True])
    monkeypatch.setattr(notifications, "enqueue_notification", delivery)
    await store.deliver_completion_events()
    with engine.connect() as connection:
        assert (
            connection.execute(
                text("SELECT COUNT(*) FROM benchmark_completion_events WHERE delivered_at IS NULL")
            ).scalar_one()
            == 1
        )
    await store.deliver_completion_events()
    await store.deliver_completion_events()
    assert delivery.call_count == 2
    assert delivery.call_args.kwargs["event_key"] == "nightly:31:2026-10-28"


def test_moving_a_window_keeps_one_completion_per_claimed_revision(database):
    engine, _ = database
    day = date(2026, 11, 25)
    default = MaintenanceWindow.from_env()
    afternoon = MaintenanceWindow(time(13, 10), time(13, 30), default.timezone)
    store.set_enabled(31, True, False)
    assert store.claim(31, day, window=default)
    store.finish(31, "continuing", [{"configuration": 1, "status": "success"}])

    assert store.set_window(afternoon, default)
    store.finalize_continuations(datetime.fromisoformat("2026-11-25T07:00:00+01:00"))
    assert store.claim(31, day, window=afternoon)
    report = [{"configuration": 1, "status": "failed", "reason": "The afternoon baseline failed"}]
    store.finish(31, "failed", report)
    store.finish(31, "failed", report)

    with engine.connect() as connection:
        events = dict(connection.execute(text("SELECT event_id, payload FROM benchmark_completion_events")).all())
    morning = events["nightly:31:2026-11-25"]
    later = events["nightly:31:2026-11-25:1"]
    assert len(events) == 2
    assert (morning["status"], morning["rounds"], morning["successful_configurations"]) == ("completed", 1, 1)
    assert (later["status"], later["rounds"], later["successful_configurations"]) == ("failed", 1, 0)
    assert later["interruption_reason"] == "The afternoon baseline failed"


def test_earlier_custom_window_freezes_the_shared_source_before_the_default_window(database, monkeypatch):
    from logos.benchmarks import recent_requests

    engine, _ = database
    monkeypatch.setenv("LOGOS_AUTOMATIC_BENCHMARK_REQUEST_USERNAME", "source-user")
    default = MaintenanceWindow.from_env()
    early = MaintenanceWindow(time(4), time(4, 40), default.timezone)
    now = datetime.fromisoformat("2026-11-25T04:15:00+01:00")
    cutoff = early.bounds(now)[0]
    assert recent_requests.freeze(default.bounds(now)[0]) is None
    store.set_enabled(31, True, False)
    assert store.set_window(early, default)
    with engine.begin() as connection:
        connection.execute(text("INSERT INTO users(id, username) VALUES (1, 'source-user')"))
        connection.execute(
            text(
                "INSERT INTO log_entry(id, model_id, user_id, privacy_level, result_status, input_payload, "
                "timestamp_request, timestamp_response) "
                "SELECT i, 11, 1, 'FULL', 'success', "
                '\'{"messages":[{"role":"user","content":"Synthetic example"}]}\'::jsonb, :cutoff, :cutoff '
                "FROM generate_series(1, 100) i"
            ),
            {"cutoff": cutoff},
        )
    assert recent_requests.policy(now)["cutoff"] is None
    assert recent_requests.freeze(now)["cutoff"] == now
    workload = recent_requests.for_model({"model_id": 11, "model_name": "model-a"}, now)
    assert workload["request_count"] == 100
    assert recent_requests.policy(now)["ready"] is True
    assert recent_requests.freeze(default.bounds(now)[0]) is None


@pytest.mark.parametrize("adopt", [False, True])
def test_finish_persists_winner_reference_and_chart_eligibility_atomically(database, adopt):
    import json

    engine, _ = database
    store.set_enabled(31, True, False)
    store.claim(31, date(2026, 10, 28))
    search = {
        "state": {"series_key": "series", "workload_id": "a" * 64, "selection_policy": SELECTION_POLICY},
        "reference_id": 1,
        "series_key": "series",
        "workload_id": "a" * 64,
    }
    with engine.begin() as connection:
        for identifier, median, throughput in [(1, 500, 55), (2, 400, 45), (3, 450, 40)]:
            configuration = {
                "workload": {"id": "a" * 64},
                "nightly": {
                    "selection_policy": SELECTION_POLICY,
                    "baseline_id": 1,
                    "reference_id": 1,
                    "series_key": "series",
                    "parameters": {"max_num_seqs": 16 if identifier == 1 else 32},
                },
            }
            metrics = {
                "aggregate_output_tokens_per_second": throughput,
                "request_totals": {"total": 1, "successful": 1, "errored": 0, "incomplete": 0},
                "replay_samples": [
                    {"source_log_id": 7, "finish_reason": "stop", "output_tokens": 100 if identifier == 1 else 72}
                ],
                "request_latency_ms": {"successful": {"percentiles": {"p50": median, "p95": 1000}}},
            }
            connection.execute(
                text(
                    "INSERT INTO model_provider_benchmarks "
                    "VALUES (:id, CAST(:config AS jsonb), CAST(:metrics AS jsonb), 1)"
                ),
                {"id": identifier, "config": json.dumps(configuration), "metrics": json.dumps(metrics)},
            )
    report = [
        {"configuration": 1, "status": "success", "benchmark_id": 1, "kind": "baseline"},
        {"configuration": 2, "status": "success", "benchmark_id": 2, "kind": "trial"},
        {
            "configuration": 3,
            "status": "success",
            "benchmark_id": 3,
            "kind": "confirmation",
            "confirms_benchmark_id": 2,
        },
    ]
    candidate = store.adoption_candidate(31, search, report)
    assert candidate["benchmark_id"] == 3
    assert store.adoption_candidate(32, search, report) is None
    if adopt:
        report.append({"status": "adopted", **candidate})
    store.finish(31, "completed", report, search)
    assert store.status(31)["optimizer"]["best_parameters"] == {"max_num_seqs": 32}
    assert store.status(31)["optimizer"]["reference_id"] == 1
    if adopt:
        assert store.status(31)["optimizer"]["production_adoption"]["benchmark_id"] == 3
    with engine.connect() as connection:
        payload = connection.execute(text("SELECT payload FROM benchmark_completion_events")).scalar_one()
        assert payload["benchmark_id"] == (3 if adopt else 2)
        assert payload["changes"] == [{"parameter": "max_num_seqs", "before": None, "after": 32}]
        comparison = connection.execute(
            text("SELECT configuration->'nightly' FROM model_provider_benchmarks WHERE id=2")
        ).scalar_one()
        assert comparison["selection_policy"] == SELECTION_POLICY
        assert comparison["eligible_for_selection"] and comparison["selection_issues"] == []
        assert comparison["length_mismatches"] == 1
        assert (
            connection.execute(
                text("SELECT payload->>'best_benchmark_id' FROM benchmark_completion_events")
            ).scalar_one()
            == "2"
        )


def test_rejected_baseline_retains_its_underlying_measurement_issue(database):
    import json

    engine, _ = database
    store.set_enabled(31, True, False)
    store.claim(31, date(2026, 10, 28))
    search = {
        "state": {"selection_policy": SELECTION_POLICY},
        "reference_id": None,
        "series_key": "worker",
        "workload_id": "w",
    }
    metrics = {
        "request_totals": {"total": 1, "successful": 1, "errored": 0, "incomplete": 0},
        "request_latency_ms": {"successful": {"percentiles": {"p95": 1000}}},
        "replay_samples": [{"source_log_id": 8, "finish_reason": "stop", "output_tokens": 100}],
    }
    with engine.begin() as connection:
        connection.execute(
            text(
                "INSERT INTO model_provider_benchmarks (id, configuration, metrics, sample_size) "
                "VALUES (9, CAST(:configuration AS jsonb), CAST(:metrics AS jsonb), 1)"
            ),
            {"configuration": json.dumps({"workload": {"id": "w"}}), "metrics": json.dumps(metrics)},
        )
    store.record_comparison(9, 9, {}, {}, search)
    reason = "Comparable median request latency is missing"
    store.finish(31, "failed", [{"configuration": 1, "benchmark_id": 9, "status": "failed", "reason": reason}], search)
    with engine.connect() as connection:
        nightly = connection.execute(
            text("SELECT configuration->'nightly' FROM model_provider_benchmarks WHERE id=9")
        ).scalar_one()
    assert nightly["eligible_for_selection"] is False
    assert nightly["selection_issues"] == [reason]


def test_opt_in_compare_and_set_and_persistent_daily_claim(database):
    assert store.status(31)["enabled"] is False
    assert store.set_enabled(31, True, False)["enabled"] is True
    with pytest.raises(ValueError):
        store.set_enabled(31, True, False)
    assert store.claim(31, date(2026, 10, 13))
    assert not store.claim(31, date(2026, 10, 13))
    assert not store.claim(31, date(2026, 10, 12))
    assert store.claim(31, date(2026, 10, 14))
    store.set_enabled(31, False, True)
    assert not store.claim(31, date(2026, 10, 15))


def test_cluster_lock_excludes_other_scheduler_and_manual_runs(database):
    _, Database = database
    with store.cluster_lock() as first:
        assert first is not None
        assert store.lock_held(first)
        with store.cluster_lock() as second:
            assert second is None
        with Database() as db:
            assert not store.manual_admission(db, 20)
    with Database() as db:
        assert store.manual_admission(db, 20)


def test_recovery_journal_blocks_manual_admission_after_lock_release(database):
    _, Database = database
    store.set_enabled(31, True, False)
    store.save(31, "recovery_required", [{"status": "stalled"}], {"provider_id": 20})
    with Database() as db:
        assert not store.manual_admission(db, 20)
    assert store.status(31)["recovery_required"]
    assert "recovery" not in store.status(31)
    store.set_enabled(31, False, True)
    with pytest.raises(ValueError):
        store.set_enabled(31, True, False)
    store.save(31, "recovered", [], None)
    with Database() as db:
        assert store.manual_admission(db, 20)


def test_progress_does_not_replace_job_result_or_renew_a_failed_job(database):
    engine, _ = database
    with engine.begin() as connection:
        connection.execute(
            text(
                "INSERT INTO jobs(id, status, result_payload) VALUES "
                "(1, 'running', '{\"stage\":\"benchmarking\"}'), (2, 'failed', '{}')"
            )
        )
    store.write_progress(1, 25, 50)
    store.write_progress(2, 25, 50)
    with engine.connect() as connection:
        assert connection.execute(text("SELECT result_payload FROM jobs WHERE id=1")).scalar() == {
            "stage": "benchmarking",
            "completed_samples": 25,
            "total_samples": 50,
        }
        assert connection.execute(text("SELECT result_payload FROM jobs WHERE id=2")).scalar() == {}


def test_deleted_deployment_keeps_recovery_and_disables_future_runs(database):
    engine, _ = database
    store.set_enabled(31, True, False)
    store.save(31, "recovery_required", [], {"provider_id": 20})
    with engine.begin() as connection:
        connection.execute(text("DELETE FROM model_provider WHERE id = 31"))
    store.disable_missing_target(31)
    assert store.status(31)["enabled"] is False
    assert store.rows()[0]["recovery"] == {"provider_id": 20}


def test_two_pair_rotation_persists_across_restart_failure_and_disable(database):
    engine, _ = database
    for pair in (31, 32, 33, 34):
        store.set_enabled(pair, True, False)
    first = date(2026, 10, 13)
    with store.cluster_lock():
        assert store.claim(31, first)
        assert store.claim(32, first)
        assert not store.claim(33, first)
    store.save(31, "failed", [], None)
    store.set_enabled(31, False, True)
    engine.dispose()  # New connections must see the consumed nightly quota.
    assert store.claimed_today(first) == 2
    with store.cluster_lock():
        assert not store.claim(33, first)
    second = date(2026, 10, 14)
    waiting = [row["model_provider_id"] for row in store.rows() if row["enabled"]]
    assert waiting == [33, 34, 32]
    with store.cluster_lock():
        assert store.claim(waiting[0], second)
        assert store.claim(waiting[1], second)
        assert not store.claim(waiting[2], second)
    store.set_enabled(31, True, False)
    assert [row["model_provider_id"] for row in store.rows()] == [31, 32, 33, 34]


def test_calibration_claim_blocks_manual_admission_and_survives_connections(database):
    engine, Database = database
    with store.cluster_lock():
        store.claim_calibration(20, "owner", automatic=True)
        store.confirm_calibration("owner")
    engine.dispose()
    assert store.calibration_claims()[0]["confirmed"]
    assert store.calibration_claims()[0]["automatic"]
    with Database() as db:
        assert not store.manual_admission(db, 20)
    store.release_calibration("old-owner")
    assert store.calibration_claims()
    store.release_calibration("owner")
    with Database() as db:
        assert store.manual_admission(db, 20)


def test_finished_job_keeps_slot_until_benchmark_cleanup_completes(database):
    engine, Database = database
    with Database() as db:
        assert store.manual_admission(db, 20)
        store.claim_benchmark(db, 7, 20)
    # A second connection must not admit another job, even without a live jobs row.
    with Database() as db:
        assert not store.manual_admission(db, 20)
    assert store.has_active_benchmarks()
    store.release_benchmark(6)
    assert store.has_active_benchmarks()
    store.release_benchmark(7)
    assert not store.has_active_benchmarks()
    with Database() as db:
        assert store.manual_admission(db, 20)


def test_old_running_job_is_not_assumed_finished(database):
    engine, Database = database
    with engine.begin() as connection:
        connection.execute(
            text(
                "INSERT INTO jobs(id, environment, status, updated_at) VALUES "
                "(7, 'model-provider-benchmark', 'running', CURRENT_TIMESTAMP - INTERVAL '1 day')"
            )
        )
    assert store.has_active_benchmarks()
    with Database() as db:
        assert not store.manual_admission(db, 20)


def test_execution_lease_survives_maintenance_lock_release(database):
    with store.execution_lock(31) as execution:
        assert execution is not None
        assert store.execution_lock_held(execution, 31)
        with store.cluster_lock() as first:
            assert first is not None
        # Another scheduler can hold maintenance, but cannot recover a live run.
        with store.cluster_lock() as recovery:
            assert recovery is not None
            with store.execution_lock(31) as blocked:
                assert blocked is None
    with store.execution_lock(31) as recovered:
        assert recovered is not None


def test_orphan_fencing_targets_only_its_nightly_jobs_and_preserves_manual_claim(database):
    engine, Database = database
    with engine.begin() as connection:
        connection.execute(text("""
            INSERT INTO jobs(id, environment, status, request_payload) VALUES
            (7, 'model-provider-benchmark', 'running', '{"nightly": true, "model_provider_id": 31}'),
            (8, 'model-provider-benchmark', 'running', '{"nightly": false, "model_provider_id": 31}'),
            (9, 'model-provider-benchmark', 'running', '{"nightly": true, "model_provider_id": 32}')
        """))
    assert store.recovery_jobs(31) == [7]
    assert store.has_active_benchmarks(excluding=[7])
    assert store.benchmark_requests_allowed(7)
    store.fence_recovery_jobs([7])
    assert not store.benchmark_requests_allowed(7)
    assert store.benchmark_requests_allowed(8)
    with Database() as db:
        assert not db.touch_model_benchmark_job(7)
        assert db.touch_model_benchmark_job(8)
    store.finish_recovery_jobs([7])
    assert store.recovery_jobs(31) == []
    with engine.connect() as connection:
        assert connection.execute(text("SELECT status FROM jobs WHERE id=7")).scalar() == "failed"
    with Database() as db:
        store.claim_benchmark(db, 8, 20)
    assert store.has_active_benchmarks(excluding=[8, 9])
    store.release_benchmark(8)
    assert not store.has_active_benchmarks(excluding=[8, 9])


def test_parallel_manual_claims_are_durable_bounded_and_provider_exclusive(database, monkeypatch):
    engine, Database = database
    monkeypatch.setenv("LOGOS_MAINTENANCE_MAX_NODES", "2")
    with Database() as db:
        assert store.manual_admission(db, 20)
        store.claim_benchmark(db, 7, 20)
    with Database() as db:
        assert not store.manual_admission(db, 20)
    with Database() as db:
        assert store.manual_admission(db, 21)
        store.claim_benchmark(db, 8, 21)
    engine.dispose()
    with Database() as db:
        assert not store.manual_admission(db, 22)
    store.release_benchmark(7)
    with Database() as db:
        assert store.manual_admission(db, 22)
        store.claim_benchmark(db, 9, 22)
    monkeypatch.setenv("LOGOS_MAINTENANCE_MAX_NODES", "1")
    with Database() as db:
        assert not store.manual_admission(db, 20)


def test_parallel_calibration_rows_survive_restart_and_release_only_matching_token(database):
    engine, Database = database
    with store.cluster_lock():
        store.claim_calibration(20, "first", automatic=True)
        store.claim_calibration(21, "second", automatic=True)
        store.confirm_calibration("first")
        store.confirm_calibration("second")
    engine.dispose()
    assert {claim["provider_id"] for claim in store.calibration_claims()} == {20, 21}
    store.release_calibration("stale-token")
    assert len(store.calibration_claims()) == 2
    store.release_calibration("first")
    assert [claim["provider_id"] for claim in store.calibration_claims()] == [21]
    with Database() as db:
        assert not store.manual_admission(db, 22)


def test_manual_job_and_cleanup_claim_count_once(database, monkeypatch):
    engine, Database = database
    monkeypatch.setenv("LOGOS_MAINTENANCE_MAX_NODES", "2")
    with engine.begin() as connection:
        connection.execute(
            text(
                "INSERT INTO jobs(id, environment, status, request_payload) VALUES "
                "(7, 'model-provider-benchmark', 'running', '{\"provider_id\": 20}')"
            )
        )
    with Database() as db:
        store.claim_benchmark(db, 7, 20)
    with Database() as db:
        assert store.manual_admission(db, 21)
    with Database() as db:
        assert not store.manual_admission(db, 20)


def test_comparison_metadata_survives_database_session_close(database):
    engine, _ = database
    with engine.begin() as connection:
        connection.execute(
            text('INSERT INTO model_provider_benchmarks(id, configuration) VALUES (1, \'{"tool":"guidellm"}\')')
        )
    store.record_comparison(1, 1, {"max_num_seqs": 16}, {"max_num_seqs": 16})
    with engine.connect() as connection:
        config = connection.execute(
            text("SELECT configuration FROM model_provider_benchmarks WHERE id = 1")
        ).scalar_one()
        assert config["nightly"]["baseline_id"] == 1
        assert config["nightly"]["selection_policy"] == SELECTION_POLICY
        assert config["tool"] == "guidellm"


def test_maintenance_holders_name_every_kind_of_slot_holder(database):
    engine, _ = database
    store.claim_calibration(2, "claim-2", automatic=True)
    with engine.begin() as connection:
        connection.execute(
            text(
                "INSERT INTO jobs (id, environment, status, request_payload) VALUES "
                "(5, 'model-provider-benchmark', 'running', "
                '\'{"provider_id": 1, "model_name": "model-a", "nightly": true}\'), '
                "(6, 'model-provider-benchmark', 'failed', '{\"provider_id\": 2, \"model_name\": \"model-b\"}'), "
                "(7, 'inference', 'running', '{}'), "
                "(8, 'model-provider-benchmark', 'completed', '{\"provider_id\": 2}')"
            )
        )
        # A finished job whose claim is still being cleaned up holds the slot too.
        connection.execute(text("INSERT INTO maintenance_benchmark (job_id, provider_id) VALUES (6, 2)"))
        connection.execute(
            text(
                "INSERT INTO nightly_benchmarks (model_provider_id, status, recovery) "
                'VALUES (31, \'restoring\', \'{"provider_id": 1, "model": "model-a"}\')'
            )
        )
    holders = store.maintenance_holders()
    (claim,) = holders["calibrations"]
    assert (claim["provider_id"], claim["provider_name"], claim["token"], claim["automatic"]) == (
        2,
        "worker-b",
        "claim-2",
        True,
    )
    assert claim["age_s"] >= 0
    benchmarks = {row["job_id"]: row for row in holders["benchmarks"]}
    assert set(benchmarks) == {5, 6}
    assert benchmarks[5]["provider_name"] == "worker-a"
    assert benchmarks[5]["model_name"] == "model-a"
    assert benchmarks[5]["nightly"] is True
    # A cancelled job keeps its status and model name while its claim is cleaned up.
    assert benchmarks[6]["status"] == "failed"
    assert (benchmarks[6]["provider_name"], benchmarks[6]["model_name"]) == ("worker-b", "model-b")
    (recovery,) = holders["recoveries"]
    assert (recovery["model_provider_id"], recovery["provider_name"], recovery["model_name"]) == (
        31,
        "worker-a",
        "model-a",
    )
    assert recovery["status"] == "restoring"


@pytest.mark.parametrize("disabled", [False, True])
def test_continuous_rounds_keep_daily_claims_and_notify_only_after_the_final_restoration(database, disabled):
    engine, _ = database
    day = date(2026, 10, 29)
    store.set_enabled(31, True, False)
    assert store.claim(31, day)
    report = [{"configuration": 1, "status": "success"}, {"configuration": 2, "status": "success"}]
    store.finish(31, "continuing", report)
    with engine.connect() as connection:
        assert connection.execute(text("SELECT COUNT(*) FROM benchmark_completion_events")).scalar_one() == 0
    assert store.claim(31, day)
    assert not store.claim(31, day)

    assert store.claimed_today(day) == 1
    store.finish(31, "continuing", report)
    store.finalize_continuations(datetime.fromisoformat("2026-10-29T07:59:59+01:00"))
    assert store.status(31)["status"] == "continuing"
    assert store.status(31)["optimizer"]["nightly_session"]["rounds"] == 2
    with pytest.raises(ValueError):
        store.set_enabled(31, True, True, None, None)
    if disabled:
        store.set_enabled(31, False, True)
    stamp = "2026-10-29T07:59:59+01:00" if disabled else "2026-10-29T08:00:00+01:00"
    store.finalize_continuations(datetime.fromisoformat(stamp))
    store.finalize_continuations(datetime.fromisoformat(stamp))
    assert store.status(31)["status"] == ("disabled" if disabled else "completed")
    with engine.connect() as connection:
        assert connection.execute(text("SELECT COUNT(*) FROM benchmark_completion_events")).scalar_one() == 1
        payload = connection.execute(text("SELECT payload FROM benchmark_completion_events")).scalar_one()
        assert payload["successful_configurations"] == 4
        assert payload["rounds"] == 2
    assert not store.claim(31, day)


def test_capacity_wait_reuses_its_daily_claim_and_emits_one_deferred_event(database):
    engine, _ = database
    day = date(2026, 10, 29)
    report = [{"status": CAPACITY_WAITING, "reason": "GPU 0 lacks free memory for warm-up"}]
    store.set_enabled(31, True, False)
    assert store.claim(31, day)
    store.finish(31, CAPACITY_WAITING, report)

    store.finalize_continuations(datetime.fromisoformat("2026-10-29T07:59:59+01:00"))
    assert store.status(31)["status"] == CAPACITY_WAITING
    workload_id = "c" * 64
    with engine.begin() as connection:
        connection.execute(
            text(
                "INSERT INTO benchmark_workloads(id, name, model_id, model_name, provenance, requests, request_count) "
                "VALUES (:id, 'Next workload', 11, 'model-a', 'synthetic', '[{}]'::jsonb, 1)"
            ),
            {"id": workload_id},
        )
    updated = store.set_enabled(31, True, True, workload_id, None)
    assert updated["workload_id"] == workload_id
    assert updated["status"] == CAPACITY_WAITING
    with engine.connect() as connection:
        assert connection.execute(text("SELECT COUNT(*) FROM benchmark_completion_events")).scalar_one() == 0
    assert store.claim(31, day)
    assert store.claimed_today(day) == 1
    store.finish(31, CAPACITY_WAITING, report)

    end = datetime.fromisoformat("2026-10-29T08:00:00+01:00")
    store.finalize_continuations(end)
    store.finalize_continuations(end)
    assert store.status(31)["status"] == "capacity_deferred"
    with engine.connect() as connection:
        event = connection.execute(text("SELECT payload FROM benchmark_completion_events")).scalar_one()
    assert (event["status"], event["rounds"], event["successful_configurations"]) == ("capacity_deferred", 0, 0)
    assert not store.claim(31, day)


def test_recovery_resumes_the_same_claim_and_records_one_final_event(database):
    engine, _ = database
    day = date(2026, 10, 29)
    store.set_enabled(31, True, False)
    report = [{"status": "success"}, {"status": "recovery_required", "reason": "GPU capacity unavailable"}]

    for attempt in range(store.MAX_RECOVERY_RESUMES + 1):
        assert store.claim(31, day)
        assert store.claimed_today(day) == 1
        store.save(31, "recovery_required", report, {"provider_id": 1})
        store.finish(31, "interrupted_recovered", report, resume_after_recovery=True)
        state = store.status(31)
        assert not state["recovery_required"]
        if attempt < store.MAX_RECOVERY_RESUMES:
            assert state["status"] == "continuing"
            with engine.connect() as connection:
                assert connection.execute(text("SELECT COUNT(*) FROM benchmark_completion_events")).scalar_one() == 0

    assert state["status"] == "interrupted_recovered"
    assert not store.claim(31, day)
    with engine.connect() as connection:
        payload = connection.execute(text("SELECT payload FROM benchmark_completion_events")).scalar_one()
    assert payload["recovery_retry_limit_reached"]
    assert payload["interruption_reason"] == "GPU capacity unavailable"
    assert payload["rounds"] == 3


def test_legacy_selection_diagnostics_keep_workloads_separate_and_explain_original_rejection(database):
    from sqlalchemy import text
    from sqlalchemy.types import JSON

    engine, _ = database
    baseline = {
        "id": 1,
        "sample_size": 1,
        "configuration": {"workload": {"id": "a"}, "nightly": {"baseline_id": 1, "series_key": "series"}},
        "metrics": {
            "aggregate_output_tokens_per_second": 40,
            "request_totals": {"total": 1, "successful": 1, "errored": 0, "incomplete": 0},
            "replay_samples": [{"source_log_id": 8, "output_tokens": 100, "finish_reason": "stop"}],
            "request_latency_ms": {"successful": {"percentiles": {"p95": 1000}}},
        },
    }

    faster = copy.deepcopy(baseline)
    faster["id"] = 2
    faster["metrics"]["aggregate_output_tokens_per_second"] = 50
    faster["metrics"]["replay_samples"][0]["output_tokens"] = 20
    other = copy.deepcopy(baseline)
    other["id"] = 3
    other["configuration"]["workload"]["id"] = "b"
    with engine.begin() as connection:
        statement = text(
            "INSERT INTO model_provider_benchmarks(id, configuration, metrics, sample_size) "
            "VALUES (:id, :configuration, :metrics, :sample_size)"
        ).bindparams(
            bindparam("configuration", type_=JSON),
            bindparam("metrics", type_=JSON),
        )
        connection.execute(statement, [baseline, faster, other])
    summary = store.selection_summary(31, "a")
    assert summary["best_observed"]["benchmark_id"] == 2
    assert summary["best_eligible"]["benchmark_id"] == 1
    assert summary["best_observed"]["issues"] == ["1 answer lengths differ by more than 20% from baseline"]
    assert {item["benchmark_id"] for item in summary["comparisons"]} == {1, 2}
    assert "source_log_id" not in str(summary)


async def test_failed_adoption_alert_is_delivered_even_with_pending_worker_recovery(database, monkeypatch):
    from importlib import import_module
    from unittest.mock import MagicMock

    notifications = import_module("logos.notifications")

    failure = {
        "status": "adoption_failed",
        "benchmark_id": 164,
        "baseline_id": 160,
        "parameters": {"max_num_batched_tokens": 2304},
        "throughput": 32.8,
        "baseline_throughput": 22.9,
        "reason": "Could not make enough GPU capacity available to load the model.",
    }
    store.set_enabled(31, True, expected=False)
    journal = {"provider_id": 1}
    for _ in range(2):
        store.save(31, "recovery_required", [failure], journal, adoption_failure=failure)

    emit = MagicMock(return_value=True)
    monkeypatch.setattr(notifications, "enqueue_notification", emit)
    await store.deliver_completion_events()
    await store.deliver_completion_events()

    assert store.status(31)["recovery_required"]
    emit.assert_called_once()
    notification_type, title, body, payload, recipients = emit.call_args.args
    assert notification_type == "benchmark_result_ready"
    assert title == "Nightly configuration adoption failed"
    assert "Benchmark #164" in body
    assert "Max batched tokens 2304" in body
    assert "32.8 tok/s (+43.2% vs. baseline #160)" in body
    assert failure["reason"] in body
    assert payload["model_id"] == 11 and payload["benchmark_id"] == 164
    assert recipients == [{"kind": "role", "role": "logos_admin"}]
    assert emit.call_args.kwargs["event_key"] == "nightly-adoption-failed:31:164"


async def test_manual_starts_share_admission_but_exclude_same_worker_and_automatic_dispatch(database, monkeypatch):
    import asyncio
    from unittest.mock import MagicMock

    from logos.benchmarks.maintenance import AUTOMATIC_CALIBRATION, MaintenanceCoordinator
    from logos.logosnode_registry import MaintenanceBusyError

    monkeypatch.setenv("LOGOS_MAINTENANCE_MAX_NODES", "1")
    service = MaintenanceCoordinator(MagicMock())
    sent, finish = asyncio.Event(), asyncio.Event()

    async def wait_for_ack(callback):
        callback(None)
        sent.set()
        await finish.wait()

    async def dispatch(callback):
        callback(None)
        return "started"

    first = asyncio.create_task(service.start_calibration(1, wait_for_ack))
    await asyncio.wait_for(sent.wait(), 5)
    try:
        assert await service.start_calibration(2, dispatch) == "started"
        with pytest.raises(MaintenanceBusyError):
            await service.start_calibration(1, dispatch)
        assert not store.claim_calibration(1, "other-replica")
        with store.cluster_lock() as exclusive:
            assert exclusive is None
    finally:
        finish.set()
        await first
    assert {row["provider_id"] for row in store.calibration_claims() if row["confirmed"]} == {1, 2}
    context = AUTOMATIC_CALIBRATION.set(True)
    try:
        with pytest.raises(MaintenanceBusyError):
            await service.start_calibration(3, dispatch)
    finally:
        AUTOMATIC_CALIBRATION.reset(context)


@pytest.fixture
def synthetic_workers(database, monkeypatch):
    """Provide worker telemetry and completed benchmark jobs against the real Nightly store."""
    import asyncio
    import json
    from unittest.mock import AsyncMock, MagicMock

    from logos.benchmarks import nightly_scheduler as scheduler
    from logos.benchmarks.reservations import benchmark_reservations
    from logos.dbutils import dbmanager

    engine, Database = database
    monkeypatch.setattr(scheduler, "DBManager", Database)
    monkeypatch.setattr(dbmanager, "DBManager", Database)
    monkeypatch.setattr(scheduler, "local_now", lambda: datetime.fromisoformat("2026-10-13T05:10:00+02:00"))
    monkeypatch.delenv("LOGOS_MAINTENANCE_MAX_NODES", raising=False)
    monkeypatch.setattr(scheduler.recent_requests, "username", lambda: None)
    pairs = {30: 3, 31: 1, 32: 2}

    def target(_db, pair):
        return {"provider_id": pairs[pair], "provider_type": "logosnode", "model_name": "model-a", "model_id": 11}

    monkeypatch.setattr(Database, "get_model_provider_benchmark_target", target)
    with engine.begin() as conn:
        conn.execute(text("INSERT INTO providers VALUES (3, 'worker-c')"))
        conn.execute(text("INSERT INTO model_provider VALUES (30, 3, 11)"))
        conn.execute(text("UPDATE model_provider SET provider_id=2, model_id=11 WHERE id=32"))
    workload = scheduler.workloads.build_snapshot(
        [
            {
                "id": 7,
                "model_id": 11,
                "model_name": "model-a",
                "privacy_level": "FULL",
                "result_status": "success",
                "input_payload": {"messages": [{"role": "user", "content": "Count to three."}]},
            }
        ],
        "Frozen synthetic request",
        "synthetic",
    )
    with Database() as db:
        scheduler.workloads.save_snapshot(db, workload)
        db.session.commit()
    for pair in pairs:
        store.set_enabled(pair, True, False, workload_id=workload["id"])

    original = {"max_num_seqs": 16, "max_num_batched_tokens": 4096}
    runtimes = {
        pid: {
            "supports_benchmark_restart": True,
            "supports_nightly_gpu_budget": True,
            "service_version": "test-version",
            "devices": {
                "nvidia_smi_available": True,
                "devices": [
                    {
                        "kind": "nvidia",
                        "device_id": f"gpu-{pid}",
                        "name": "Synthetic GPU",
                        "memory_total_mb": 24576,
                        "extra": {"index": 0, "compute_capability": "8.0"},
                    }
                ],
            },
            "lanes": [
                {
                    "lane_id": "serving",
                    "model": "model-a",
                    "runtime_state": "running",
                    "sleep_state": "awake",
                    "active_requests": 0,
                    "nightly_vllm_version": "0.26.0",
                    "nightly_engine_fingerprint": "c" * 64,
                    "launch_settings": {"kv_cache_dtype": "auto", "speculative_config": ""},
                    "lane_config": {
                        "lane_id": "serving",
                        "model": "model-a",
                        "gpu_devices": "0",
                        "vllm": True,
                        "vllm_config": dict(original),
                    },
                }
            ],
        }
        for pid in pairs.values()
    }
    holds = set()
    acquired = []
    released = []
    registry = MagicMock()
    registry.is_calibrating.return_value = registry.is_cordoned.return_value = False
    registry.peek_runtime_snapshot.side_effect = lambda pid: {"runtime": runtimes[pid]}

    async def command(pid, action, params, timeout_seconds, on_dispatched=None):
        runtime = runtimes[pid]
        if action in ("get_runtime", "get_lanes"):
            return copy.deepcopy(runtime)
        if action == "check_nightly_gpu_budget":
            if pid == 3:
                raise scheduler.LogosNodeCommandError("GPU is busy", reason_code=scheduler.NIGHTLY_GPU_BUDGET_REASON)
            assert pid not in holds
            acquired.append(pid)
            holds.add(pid)
            return {"required_mib_by_gpu": {"0": 12288}}
        if action == "release_nightly_gpu_budget":
            if pid in holds:
                assert runtime["lanes"][0]["lane_config"]["vllm_config"] == original
                released.append(pid)
                holds.remove(pid)
            return {}
        assert action == "reconfigure_lane" and pid in holds
        lane = runtime["lanes"][0]
        lane["lane_config"].update(params["updates"])
        reply = asyncio.get_running_loop().create_future()
        reply.set_result({"lifecycle_revision": 1})
        on_dispatched(reply)
        return {**lane, "restarted": True}

    registry.send_command = AsyncMock(side_effect=command)
    planner = MagicMock()
    planner.is_lane_locked.return_value = planner.is_worker_locked.return_value = False
    planner._facade.model_inflight_requests.return_value = 0
    planner._facade.reserve_model_for_drain.side_effect = benchmark_reservations.reserve_nightly

    # The second worker runs out of candidates partway through its second round.
    async def propose(pid, current, limits, choices, attempted, leading, observations):
        options = ({"max_num_seqs": value} for value in range(17, 17 + (14 if pid == 1 else 6)))
        return next((option for option in options if option not in attempted), None), "rule"

    jobs = []
    seen = set()

    async def submit(pair, settings):
        pid = pairs[pair]
        assert holds == {pid}
        assert not benchmark_reservations.allows(pid, "model-a", "production")
        assert settings.workload_id == workload["id"] and settings.samples == 1
        config = runtimes[pid]["lanes"][0]["lane_config"]
        config["vllm_config"] = scheduler.apply_serving_overrides(original, settings.serving_overrides)
        serving = scheduler.lane_serving_configuration(runtimes[pid]["lanes"][0])
        value = settings.serving_overrides.max_num_seqs
        # Trials improve the median, but replays do not confirm the improvement.
        median = 500 if value is None or (pid, value) in seen else 400
        seen.add((pid, value))
        benchmark_id = 100 + len(jobs)
        job_id = 700 + len(jobs)
        jobs.append((pair, job_id, benchmark_id, value))
        metrics = {
            "aggregate_output_tokens_per_second": 50,
            "request_totals": {"total": 1, "successful": 1, "errored": 0, "incomplete": 0},
            "request_latency_ms": {"successful": {"percentiles": {"p50": median, "p95": 1000}}},
            "replay_samples": [{"source_log_id": 7, "finish_reason": "stop", "output_tokens": 3}],
        }
        with engine.begin() as conn:
            conn.execute(
                text(
                    "INSERT INTO jobs (id, environment, status) VALUES (:id, 'model-provider-benchmark', "
                    "'completed')"
                ),
                {"id": job_id},
            )
            conn.execute(
                text(
                    "INSERT INTO model_provider_benchmarks (id, configuration, metrics, sample_size, "
                    "model_provider_id) VALUES (:id, CAST(:config AS jsonb), CAST(:metrics AS jsonb), 1, :pair)"
                ),
                {
                    "id": benchmark_id,
                    "config": json.dumps({"workload": {"id": workload["id"]}, "serving": serving}),
                    "metrics": json.dumps(metrics),
                    "pair": pair,
                },
            )
        return job_id, asyncio.create_task(asyncio.sleep(0, result=benchmark_id))

    def new_scheduler():
        service = scheduler.NightlyScheduler(registry, planner)
        service._next_trial = propose
        service.submit = submit
        return service

    try:
        yield new_scheduler, jobs, acquired, released
        assert not holds
        assert all(benchmark_reservations.allows(pid, "model-a", "production") for pid in pairs.values())
    finally:
        for pair in pairs:
            benchmark_reservations.release(-pair)


@pytest.mark.parametrize("restart_at_checkpoint", [False, True])
async def test_worker_blocks_share_one_measured_baseline_across_five_rounds(
    database, synthetic_workers, monkeypatch, restart_at_checkpoint
):
    """Two available workers share the window while a third lacks GPU capacity."""
    from itertools import groupby

    engine, _ = database
    new_scheduler, jobs, acquired, released = synthetic_workers
    service = new_scheduler()
    if restart_at_checkpoint:
        # Lose the execution lease after PostgreSQL commits round 1, while the lane is still held.
        finish = store.finish
        lock_held = store.execution_lock_held

        def checkpoint(pair, state, report, *args, **kwargs):
            finish(pair, state, report, *args, **kwargs)
            if kwargs.get("next_round_recovery"):
                monkeypatch.setattr(store, "execution_lock_held", lambda *_: False)

        monkeypatch.setattr(store, "finish", checkpoint)
        await service.tick()
        assert acquired == [1] and released == []
        assert store.status(31)["recovery_required"]
        assert store.status(31)["optimizer"]["nightly_session"]["trials_used"] == 4
        monkeypatch.setattr(store, "finish", finish)
        monkeypatch.setattr(store, "execution_lock_held", lock_held)
        service = new_scheduler()
    await service.tick()
    assert [pair for pair, _ in groupby(job[0] for job in jobs)] == [31, 32]
    assert acquired == released == ([1, 1, 2] if restart_at_checkpoint else [1, 2])
    assert store.status(30)["status"] == CAPACITY_WAITING
    baselines = {pair: benchmark_id for pair, _, benchmark_id, value in jobs if value is None}
    assert [pair for pair, _, _, value in jobs if value is None] == [31, 32]
    with engine.connect() as conn:
        rows = list(
            conn.execute(
                text(
                    "SELECT model_provider_id, id, configuration->'nightly' FROM "
                    "model_provider_benchmarks ORDER BY id"
                )
            )
        )
        events = {
            payload["model_provider_id"]: payload
            for payload in conn.execute(text("SELECT payload FROM benchmark_completion_events")).scalars()
        }
    assert len(rows) == len(jobs)
    assert all(nightly["baseline_id"] == baselines[pair] for pair, _, nightly in rows)
    confirmations = [(pair, nightly) for pair, _, nightly in rows if nightly["selection_source"] == "confirmation"]
    assert [pair for pair, _ in confirmations] == [31, 31, 31, 32, 32]
    for pair, confirmation in confirmations:
        trial = next(nightly for _, identifier, nightly in rows if identifier == confirmation["confirms_benchmark_id"])
        assert trial["parameters"] == confirmation["parameters"]
        assert trial["baseline_id"] == baselines[pair]
    assert [events[pair]["rounds"] for pair in (31, 32)] == [3, 2]
    for pair in (31, 32):
        assert events[pair]["successful_configurations"] == sum(job[0] == pair for job in jobs)


async def test_worker_engine_change_starts_a_new_baseline_within_the_same_window(
    database, synthetic_workers, monkeypatch
):
    engine, _ = database
    new_scheduler, jobs, acquired, released = synthetic_workers
    service = new_scheduler()
    finish = store.finish

    def change_after_first_round(pair, state, report, *args, **kwargs):
        finish(pair, state, report, *args, **kwargs)
        if pair == 31 and kwargs.get("next_round_recovery"):
            lane = service.registry.peek_runtime_snapshot(1)["runtime"]["lanes"][0]
            lane["nightly_engine_fingerprint"] = "d" * 64
            monkeypatch.setattr(store, "finish", finish)

    monkeypatch.setattr(store, "finish", change_after_first_round)
    await service.tick()
    assert acquired == released == [1, 2]
    baselines = [result for pair, _, result, value in jobs if pair == 31 and value is None]
    assert len(baselines) == 2
    with engine.connect() as conn:
        references = conn.execute(
            text(
                "SELECT id, configuration->'nightly'->>'baseline_id' FROM model_provider_benchmarks "
                "WHERE model_provider_id=31 ORDER BY id"
            )
        ).all()
    for benchmark_id, baseline_id in references:
        assert int(baseline_id) == (baselines[0] if benchmark_id < baselines[1] else baselines[1])


async def test_worker_reconnect_during_confirmation_requires_a_fresh_baseline(database, synthetic_workers):
    from logos.benchmarks.nightly import NIGHTLY_JOB_KIND

    engine, _ = database
    new_scheduler, jobs, acquired, released = synthetic_workers
    service = new_scheduler()
    submit = service.submit
    snapshot = service.registry.peek_runtime_snapshot.side_effect
    sessions = {pid: f"session-{pid}" for pid in (1, 2, 3)}
    service.registry.peek_runtime_snapshot.side_effect = lambda pid: {**snapshot(pid), "session_id": sessions[pid]}
    interrupted = []

    async def reconnect_on_confirmation(pair, settings):
        job_id, task = await submit(pair, settings)
        if pair == 31 and NIGHTLY_JOB_KIND.get() == "confirmation" and not interrupted:
            benchmark_id = jobs[-1][2]
            # This replay would confirm the trial's improvement if it came from the same execution.
            with engine.begin() as conn:
                conn.execute(
                    text(
                        "UPDATE model_provider_benchmarks SET metrics = "
                        "jsonb_set(metrics, '{request_latency_ms,successful,percentiles,p50}', '400') WHERE id = :id"
                    ),
                    {"id": benchmark_id},
                )
            sessions[1] = "worker-a-reconnected"
            interrupted.append(benchmark_id)
        return job_id, task

    service.submit = reconnect_on_confirmation
    await service.tick()
    await service.tick()
    assert acquired == released
    with engine.connect() as conn:
        confirmation = conn.execute(
            text("SELECT configuration->'nightly' FROM model_provider_benchmarks WHERE id=:id"), {"id": interrupted[0]}
        ).scalar_one()
    assert confirmation["selection_source"] == "confirmation"
    assert not confirmation["eligible_for_selection"]
    assert "Measurement environments differ" in confirmation["selection_issues"]
    assert not store.status(31)["optimizer"].get("production_adoption")
    baselines = [result for pair, _, result, value in jobs if pair == 31 and value is None]
    assert len(baselines) == 2 and baselines[0] < interrupted[0] < baselines[1]


@pytest.mark.parametrize("change", ["disable", "move_window"])
async def test_schedule_change_between_rounds_restores_the_model_block(synthetic_workers, monkeypatch, change):
    from logos.benchmarks import nightly_scheduler as scheduler

    new_scheduler, jobs, acquired, released = synthetic_workers
    finish = store.finish
    previous_window = MaintenanceWindow.current()
    next_window = MaintenanceWindow(time(6), time(8), previous_window.timezone)

    def change_after_first_round(pair, state, report, *args, **kwargs):
        finish(pair, state, report, *args, **kwargs)
        if pair == 31 and kwargs.get("next_round_recovery"):
            monkeypatch.setattr(store, "finish", finish)
            if change == "disable":
                store.set_enabled(pair, enabled=False, expected=True)
            else:
                assert store.set_window(next_window, previous_window)

    monkeypatch.setattr(store, "finish", change_after_first_round)
    await new_scheduler().tick()
    assert len([job for job in jobs if job[0] == 31]) == 6  # Baseline, 4 trials, confirmation.
    assert not store.status(31)["recovery_required"]
    assert released == acquired
    if change == "disable":
        assert store.status(31)["status"] == "disabled"
        assert released == [1, 2]
    else:
        assert released == [1]
        first_baseline = jobs[0][2]
        monkeypatch.setattr(scheduler, "local_now", lambda: datetime.fromisoformat("2026-10-13T06:10:00+02:00"))
        await new_scheduler().tick()
        baselines = [result for pair, _, result, value in jobs if pair == 31 and value is None]
        assert len(baselines) == 2 and baselines[0] == first_baseline and baselines[1] != first_baseline


def test_worker_claim_recovers_before_preparation_and_preserves_a_split_budget(database):
    engine, _ = database
    day = date(2026, 10, 29)
    window = MaintenanceWindow.from_env()
    args = {"window": window, "worker_id": 1, "worker_plan": [31, 32]}
    store.set_enabled(31, True, False)
    assert store.claim(31, day, **args)
    engine.dispose()  # The process exited before writing a preparation journal.
    assert store.claim(31, day, **args)
    before = store.status(31)["optimizer"]["nightly_session"]
    assert before["trial_budget"] == 6 and before["trials_used"] == 0
    store.save(31, "running", [], {"trial_jobs": [201, 202]})
    store.finish(31, "continuing", [{"kind": "trial", "status": "failed", "job_id": 202}])
    assert store.claim(31, day, **args)
    resumed = store.status(31)["optimizer"]["nightly_session"]
    assert resumed["worker_plan"] == [31, 32]
    assert resumed["trial_budget"] == 6 and resumed["trials_used"] == 2

    updated = MaintenanceWindow(time(13), time(14))
    assert store.set_window(updated, window)
    assert store.claim(31, day, window=updated, worker_id=1, worker_plan=[31])
    fresh = store.status(31)["optimizer"]["nightly_session"]
    assert fresh["trial_budget"] == 12 and fresh["trials_used"] == 0
    assert fresh["window_revision"] == before["window_revision"] + 1
    store.finalize_continuations(datetime.fromisoformat("2026-10-29T14:00:00+01:00"))
    ended = store.status(31)
    assert ended["status"] == "interrupted_recovered"
    assert ended["optimizer"]["nightly_session"]["rounds"] == 0


def test_trial_and_budget_debit_commit_together(database):
    engine, Database = database
    day = date(2026, 10, 29)
    store.set_enabled(31, True, False)
    assert store.claim(31, day, worker_id=1, worker_plan=[31])
    store.save(31, "running", [], {"lane_id": "test-lane", "trial_start_key": "original-lane"})
    with engine.begin() as conn:
        conn.execute(text("ALTER TABLE jobs ALTER COLUMN id ADD GENERATED BY DEFAULT AS IDENTITY"))
        for column in ("api_key_id", "team_id", "user_id"):
            conn.execute(text(f"ALTER TABLE jobs ADD COLUMN {column} integer"))

    def dispatch(kind, parameters=None):
        with Database() as db:
            job = db.create_job_record(
                {"serving_overrides": parameters or {}}, None, None, None, "model-provider-benchmark", commit=False
            )
            store.journal_job(db, 31, job, kind)
            return job

    dispatch("baseline")
    trial = dispatch("trial", {"max_num_seqs": 17, "kv_cache_dtype": None})
    confirmed = dispatch("confirmation")
    recovery = store.rows()[0]["recovery"]
    assert recovery["last_job_id"] == confirmed
    assert recovery["trial_jobs"] == [trial]

    store.set_enabled(31, False, True)
    with pytest.raises(RuntimeError, match="maintenance window"):
        dispatch("trial")
    with engine.connect() as conn:
        assert conn.execute(text("SELECT count(*) FROM jobs")).scalar_one() == 3

    # A scheduler can recover a submitted trial before its result reached the round report.
    store.finish(31, "interrupted_recovered", [])
    session = store.status(31)["optimizer"]["nightly_session"]
    assert session["trials_used"] == 1
    assert session["default_dataset_trials"] == {"start_key": "original-lane", "parameters": [{"max_num_seqs": 17}]}


@pytest.mark.parametrize("crashed", [False, True])
def test_p95_recheck_jobs_spend_budget_and_recovery_keeps_terminal_evidence(database, crashed):
    engine, Database = database
    store.set_enabled(31, True, False)
    assert store.claim(31, date(2026, 10, 29), worker_id=1, worker_plan=[31])
    store.save(31, "running", [], {"lane_id": "test-lane", "p95_recheck_for": 42})
    with engine.begin() as conn:
        conn.execute(
            text(
                "INSERT INTO model_provider_benchmarks (id, model_provider_id, configuration) "
                "VALUES (42, 31, CAST(:config AS jsonb))"
            ),
            {"config": '{"nightly":{"eligible_for_selection":false}}'},
        )
    evidence = {"status": "started", "candidate_id": 42, "repeat_passed": None}
    store.save_p95_recheck(31, evidence)
    for job, role in [(701, "baseline"), (702, "candidate")]:
        with Database() as db:
            db.session.execute(
                text(
                    "INSERT INTO jobs (id, environment, status) VALUES (:job, 'model-provider-benchmark', 'completed')"
                ),
                {"job": job},
            )
            store.journal_job(db, 31, job, "p95_recheck_" + role)
        evidence["repeat_" + role] = {"job_id": job}
        store.save_p95_recheck(31, evidence)
    if not crashed:
        store.save_p95_recheck(31, {**evidence, "status": "completed", "repeat_passed": True})

    store.finish(31, "interrupted_recovered" if crashed else "completed", [])
    session = store.status(31)["optimizer"]["nightly_session"]
    assert session["trials_used"] == 2 and session["successful_configurations"] == 0
    assert session["p95_recheck_for"] == 42
    # A stale writer after recovery must not reopen the diagnostic.
    store.save_p95_recheck(31, {**evidence, "status": "started"})
    with engine.connect() as conn:
        [comparison] = conn.execute(text("SELECT configuration->'nightly' FROM model_provider_benchmarks")).scalars()
    assert comparison["eligible_for_selection"] is False
    assert comparison["p95_recheck"]["status"] == ("partial" if crashed else "completed")
    assert comparison["p95_recheck"]["repeat_passed"] == (None if crashed else True)
    assert comparison["p95_recheck"]["repeat_baseline"]["job_id"] == 701
