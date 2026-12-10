import json
from datetime import datetime, timedelta

import pytest
import test_nightly_store
from sqlalchemy import text

from logos.benchmarks import recent_requests

database = test_nightly_store.database

pytestmark = pytest.mark.integration
START = datetime.fromisoformat("2026-10-29T05:00:00+01:00")


def seed(engine, count=100):
    with engine.begin() as connection:
        connection.execute(text("INSERT INTO users VALUES (1, 'source.user'), (2, 'another.user')"))
        connection.execute(text("INSERT INTO nightly_benchmarks(model_provider_id, enabled) VALUES (31, true)"))
        connection.execute(
            text(
                "INSERT INTO log_entry(id, user_id, model_id, privacy_level, result_status, input_payload, "
                "timestamp_request, timestamp_response) SELECT i, 1, CASE WHEN i % 2 = 0 THEN 12 ELSE 11 END, "
                "'FULL', 'success', "
                '\'{"messages":[{"role":"user","content":"Synthetic request"}]}\', '
                ":start - (:count - i) * interval '1 second', :start - (:count - i) * interval '1 second' "
                "FROM generate_series(1, :count) i"
            ),
            {"start": START, "count": count},
        )


def test_sample_from_latest_two_thousand_is_shared_across_models_and_survives_cleanup(database, monkeypatch):
    engine, _ = database
    monkeypatch.setenv("LOGOS_AUTOMATIC_BENCHMARK_REQUEST_USERNAME", "source.user")
    seed(engine, count=2500)
    first = recent_requests.freeze(START)
    assert first["user_id"] == 1
    ids = [row["source_log_id"] for row in first["requests"]]
    assert len(set(ids)) == len(ids) == 100
    assert ids == sorted(ids, reverse=True)
    assert min(ids) >= 501
    assert min(ids) < 2401
    with engine.begin() as connection:
        connection.execute(text("DELETE FROM log_entry"))
    second = recent_requests.freeze(START + timedelta(hours=1))
    assert second["requests"] == first["requests"]
    model_a = recent_requests.for_model({"model_id": 11, "model_name": "model-a"}, START)
    model_b = recent_requests.for_model({"model_id": 12, "model_name": "model-b"}, START)
    assert model_a["request_count"] == model_b["request_count"] == 100
    assert model_a["requests"] == model_b["requests"]
    assert model_a["id"] != model_b["id"]
    assert datetime.fromisoformat(model_a["source_selection"]["cutoff"]) == START


@pytest.mark.parametrize(
    "field, value",
    [
        ("user_id", "2"),
        ("privacy_level", "'BILLING'"),
        ("result_status", "'failed'"),
        ("environment", "'model-provider-benchmark'"),
        ("timestamp_response", "'2026-10-29T05:01:00+01:00'"),
        ("input_payload", "NULL"),
    ],
)
def test_wrong_owner_non_full_failed_replay_and_late_requests_do_not_enter_selection(
    database, monkeypatch, field, value
):
    engine, _ = database
    monkeypatch.setenv("LOGOS_AUTOMATIC_BENCHMARK_REQUEST_USERNAME", "source.user")
    seed(engine, count=100)
    with engine.begin() as connection:
        connection.execute(text(f"UPDATE log_entry SET {field} = {value} WHERE id = 50"))
    selected = recent_requests.freeze(START)
    assert selected["requests"] is None
    assert "99 of 100" in selected["error"]
    with pytest.raises(ValueError, match="99 of 100"):
        recent_requests.for_model({"model_id": 11, "model_name": "model-a"}, START)


def test_failure_stays_frozen_after_more_requests_qualify(database, monkeypatch):
    engine, _ = database
    monkeypatch.setenv("LOGOS_AUTOMATIC_BENCHMARK_REQUEST_USERNAME", "source.user")
    seed(engine, count=99)
    first = recent_requests.freeze(START + timedelta(hours=1))
    assert first["cutoff"] == START + timedelta(hours=1)
    assert "99 of 100" in first["error"]
    with engine.begin() as connection:
        connection.execute(
            text(
                "INSERT INTO log_entry SELECT 100, model_id, privacy_level, result_status, environment, "
                "input_payload, user_id, :late, :late FROM log_entry WHERE id = 99"
            ),
            {"late": START + timedelta(minutes=61)},
        )
    assert recent_requests.freeze(START + timedelta(hours=2))["error"] == first["error"]


def test_selected_mode_and_outside_window_do_not_freeze(database, monkeypatch):
    monkeypatch.delenv("LOGOS_AUTOMATIC_BENCHMARK_REQUEST_USERNAME", raising=False)
    assert recent_requests.freeze(START) is None
    monkeypatch.setenv("LOGOS_AUTOMATIC_BENCHMARK_REQUEST_USERNAME", "source.user")
    assert recent_requests.freeze(START - timedelta(seconds=1)) is None
    assert recent_requests.freeze(START + timedelta(hours=3)) is None


def test_unsupported_inputs_block_the_cohort_without_exposing_prompts_in_policy(database, monkeypatch):
    engine, _ = database
    monkeypatch.setenv("LOGOS_AUTOMATIC_BENCHMARK_REQUEST_USERNAME", "source.user")
    seed(engine, count=100)
    with engine.begin() as connection:
        connection.execute(
            text("UPDATE log_entry SET input_payload = input_payload || CAST(:extra AS jsonb) WHERE id=100"),
            {"extra": json.dumps({"n": 2})},
        )
    assert "unsupported" in recent_requests.freeze(START)["error"]
    info = recent_requests.policy(START)
    assert info["ready"] is False
    assert "requests" not in info


def test_mixed_native_messages_and_chat_requests_keep_their_protocol_and_controls(database, monkeypatch):
    engine, _ = database
    monkeypatch.setenv("LOGOS_AUTOMATIC_BENCHMARK_REQUEST_USERNAME", "source.user")
    seed(engine, count=100)
    with engine.begin() as connection:
        connection.execute(
            text("UPDATE log_entry SET input_payload = input_payload || CAST(:extra AS jsonb) WHERE id=100"),
            {"extra": json.dumps({"system": "Synthetic system", "thinking": {"type": "adaptive"}, "max_tokens": 8192})},
        )
    frozen = recent_requests.freeze(START)
    assert frozen["error"] is None
    assert frozen["requests"][0]["operation"] == "messages"
    assert frozen["requests"][0]["body"]["thinking"] == {"type": "adaptive"}
    assert frozen["requests"][0]["body"]["max_tokens"] == 8192
    assert frozen["requests"][1]["operation"] == "chat/completions"


def test_requests_completed_after_window_opens_qualify_at_benchmark_start(database, monkeypatch):
    engine, _ = database
    monkeypatch.setenv("LOGOS_AUTOMATIC_BENCHMARK_REQUEST_USERNAME", "source.user")
    seed(engine)
    cutoff = START + timedelta(minutes=17)
    with engine.begin() as connection:
        connection.execute(text("UPDATE log_entry SET timestamp_response = :cutoff WHERE id = 100"), {"cutoff": cutoff})
    source = recent_requests.freeze(cutoff)
    assert source["cutoff"] == cutoff
    assert len(source["requests"]) == 100
    assert source["requests"][0]["source_log_id"] == 100


@pytest.mark.parametrize("count", [37, 50])
def test_stored_samples_keep_their_actual_size(database, monkeypatch, count):
    engine, _ = database
    monkeypatch.setenv("LOGOS_AUTOMATIC_BENCHMARK_REQUEST_USERNAME", "source.user")
    seed(engine)
    with engine.begin() as connection:
        connection.execute(
            text(
                "INSERT INTO nightly_request_sources(day, username, user_id, cutoff, requests) "
                "SELECT :day, 'source.user', 1, :cutoff, jsonb_agg(jsonb_build_object("
                "'source_log_id', id, 'operation', 'chat/completions', 'body', input_payload) ORDER BY id) "
                "FROM log_entry WHERE id <= :count"
            ),
            {"day": START.date(), "cutoff": START, "count": count},
        )
    workload = recent_requests.for_model({"model_id": 11, "model_name": "model-a"}, START)
    assert (
        len(workload["requests"])
        == workload["request_count"]
        == recent_requests.policy(START)["request_count"]
        == count
    )


def test_new_source_username_overrides_the_previous_setting(monkeypatch):
    monkeypatch.setenv("LOGOS_NIGHTLY_REQUEST_USERNAME", "previous.user")
    monkeypatch.delenv("LOGOS_AUTOMATIC_BENCHMARK_REQUEST_USERNAME", raising=False)
    assert recent_requests.username() == "previous.user"
    monkeypatch.setenv("LOGOS_AUTOMATIC_BENCHMARK_REQUEST_USERNAME", " updated.user ")
    assert recent_requests.username() == "updated.user"
    monkeypatch.setenv("LOGOS_AUTOMATIC_BENCHMARK_REQUEST_USERNAME", "")
    assert recent_requests.username() == ""
