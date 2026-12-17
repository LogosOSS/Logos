"""Run with --noconftest and IMAGE_BATCH_TEST_DB_URL pointing to a migrated disposable PostgreSQL."""

import json
import os
from uuid import uuid4

import pytest

pytestmark = pytest.mark.integration


@pytest.fixture
def database(monkeypatch):
    url = os.getenv("IMAGE_BATCH_TEST_DB_URL")
    if not url:
        pytest.skip("Set IMAGE_BATCH_TEST_DB_URL to a migrated PostgreSQL test database")
    from sqlalchemy import MetaData, create_engine
    from sqlalchemy.orm import sessionmaker

    from logos.dbutils import dbmanager

    engine = create_engine(url)
    try:
        with engine.connect() as conn:
            transaction = conn.begin()
            monkeypatch.setattr(dbmanager, "_ENGINE", engine)
            monkeypatch.setattr(
                dbmanager, "_SESSION_FACTORY", sessionmaker(bind=conn, join_transaction_mode="create_savepoint")
            )
            monkeypatch.setattr(dbmanager, "_METADATA", MetaData())
            monkeypatch.setattr(dbmanager, "_METADATA_REFLECTED", False)
            try:
                with dbmanager.DBManager() as db:
                    yield db
            finally:
                transaction.rollback()
    finally:
        engine.dispose()


@pytest.fixture
def image_models(database):
    from sqlalchemy import text

    db = database
    tag = uuid4().hex
    provider = db.session.execute(
        text("""
            INSERT INTO providers(name, base_url, provider_type, cloud_provider_type, auth_name, auth_format)
            VALUES (:n,'https://provider.invalid','cloud','azure','api-key','%s') RETURNING id
        """),
        {"n": "test-provider-" + tag},
    ).scalar_one()
    chat, image = [
        db.session.execute(text("INSERT INTO models(name) VALUES (:n) RETURNING id"), {"n": name + tag}).scalar_one()
        for name in ("test-chat-", "test-image-")
    ]
    db.session.execute(
        text("INSERT INTO model_provider(model_id,provider_id) VALUES (:model,:provider)"),
        [{"model": model, "provider": provider} for model in (chat, image)],
    )
    for model, kind, rate in (
        (chat, "billed_input_uncached", 200000),
        (chat, "billed_output_text", 800000),
        (image, "billed_input_uncached", 500000),
        (image, "billed_output_text", 1000000),
        (image, "billed_output_image_tokens", 3200000),
    ):
        db.session.execute(text("INSERT INTO token_types(name) VALUES (:kind) ON CONFLICT DO NOTHING"), {"kind": kind})
        db.session.execute(
            text("""
                INSERT INTO token_prices(type_id,model_id,provider_id,unit,service_tier,valid_from,price_per_k_unit)
                SELECT id,:model,:provider,'token','default','2025-01-01',:rate FROM token_types WHERE name=:kind
            """),
            {"model": model, "provider": provider, "kind": kind, "rate": rate},
        )

    chat_name = "test-chat-" + tag
    image_name = "test-image-" + tag
    request = {"model": chat_name, "tools": [{"type": "image_generation", "model": image_name}]}
    response = {
        "model": chat_name,
        "usage": {"input_tokens": 515, "output_tokens": 96, "total_tokens": 611},
        "output": [{"type": "image_generation_call", "result": "AA=="}, {"type": "message"}],
        "tool_usage": {
            "image_gen": {
                "input_tokens": 57,
                "input_tokens_details": {"image_tokens": 0, "text_tokens": 57},
                "output_tokens": 458,
                "output_tokens_details": {"image_tokens": 272, "text_tokens": 186},
                "total_tokens": 515,
            }
        },
    }

    return provider, chat, image, request, response


def test_only_the_settler_reads_provider_pricing_inputs(database, image_models):
    provider, _, _, _, _ = image_models
    upstream = "batch-" + uuid4().hex
    pricing = {"item": {"url": "images/generations", "model": "image-batch", "size": "64x32"}}
    database.register_batch_object(
        kind="batch",
        upstream_id=upstream,
        provider_id=provider,
        api_key_id=None,
        team_id=None,
        user_id=None,
        request_metadata={"billing": pricing},
    )
    owner = database.get_batch_object("batch", upstream)
    assert owner["request_metadata"] is None
    assert database.claim_batch_for_settlement(owner["id"])
    assert database.get_batch_billing_inputs(owner["id"]) == pricing
    database.mark_batch_settled(owner["id"])
    assert database.get_batch_billing_inputs(owner["id"]) is None


def test_image_batch_jsonl_settles_both_models_once_and_preserves_unknown_price(database, image_models, monkeypatch):
    from sqlalchemy import text

    from logos.batch_api import _input_model_map, _usage_rows_from_output
    from logos.dbutils import dbmanager

    db = database
    provider, chat, image, request, response = image_models
    tag = uuid4().hex
    chat_name = request["model"]

    def settle(line):
        source = json.dumps({"custom_id": line, "method": "POST", "url": "/v1/responses", "body": request}).encode()
        result = json.dumps({"custom_id": line, "response": {"status_code": 200, "body": response}}).encode()
        rows = _usage_rows_from_output(
            result, {"id": tag}, {"id": provider}, {chat_name: chat}, _input_model_map(source), {}
        )
        return db.record_batch_usage(rows)

    def entry(line):
        return db.session.execute(
            text("""
                SELECT le.model_id, (le.classification_statistics #>> '{billing,image_tool,model_id}')::int,
                       (le.classification_statistics
                        #>> '{billing,image_tool,quantities,completion_image_tokens}')::int,
                       le.settled_cost_micro_cents, le.cost_finalized,
                       le.classification_statistics #>> '{billing,issue}', cost.cost_micro_cents
                FROM log_entry le
                JOIN log_entry_cost cost ON cost.log_entry_id=le.id WHERE le.request_id=:request
            """),
            {"request": f"batch-{tag}-{line}"},
        ).one()

    assert settle("priced") == 1
    assert settle("priced") == 0
    assert tuple(entry("priced")) == (chat, image, 272, 1264700, True, None, 1264700)
    with monkeypatch.context() as patch:
        patch.setattr(dbmanager, "_SETTLED_COST_SNAPSHOT_SQL", "SELECT 1 / 0 FROM log_entry le WHERE {where_clause}")
        assert settle("interrupted") == 1
    assert settle("interrupted") == 0
    assert tuple(entry("interrupted")) == (chat, image, 272, None, False, None, 1264700)
    db.session.execute(
        text("""
            DELETE FROM token_prices WHERE model_id=:model AND provider_id=:provider
            AND type_id=(SELECT id FROM token_types WHERE name='billed_output_text')
        """),
        {"model": image, "provider": provider},
    )
    assert tuple(entry("interrupted")) == (chat, image, 272, None, False, None, None)
    assert entry("priced").cost_micro_cents == 1264700
    assert settle("incomplete-tariff") == 1
    assert tuple(entry("incomplete-tariff")) == (chat, image, 272, None, True, "unknown_price", None)


@pytest.mark.parametrize("privacy", ["BILLING", "FULL"])
def test_image_billing_survives_classification_and_payload_writes(database, image_models, privacy):
    from sqlalchemy import text

    db = database
    provider, chat, *_ = image_models
    log_id = db.session.execute(
        text("""
            INSERT INTO log_entry(timestamp_request, privacy_level, classification_statistics)
            VALUES (now(), CAST(:privacy AS logging_enum), '{"routing_decision":{"mode":"named"}}') RETURNING id
        """),
        {"privacy": privacy},
    ).scalar_one()
    quantities = {"completion_image_tokens": 2, "prompt_image_tokens": 0}
    db.finalize_billing_row(
        log_id,
        {"prompt_tokens": 8},
        image_tool=(None, quantities),
        model_id=chat,
        provider_id=provider,
        result_status="success",
    )
    db.store_response_payload(log_id, {}, settle_cost=True)
    db.session.execute(
        text("""
            UPDATE log_entry SET classification_statistics = logos_merge_billing_metadata(
                classification_statistics, jsonb_build_object('notice_id', 17)) WHERE id=:log
        """),
        {"log": log_id},
    )
    payload = {"output": "test result"}
    db.set_response_payload(log_id, payload, classified={"billing": {"issue": "forged"}, "first": 1})
    db.store_response_payload(log_id, payload, classified={"billing": {}, "second": 2}, settle_cost=True)
    stats, stored_payload = db.session.execute(
        text("SELECT classification_statistics, response_payload FROM log_entry WHERE id=:log"),
        {"log": log_id},
    ).one()
    assert stats["billing"]["image_tool"].get("model_id") is None
    assert stats["billing"]["image_tool"]["quantities"] == quantities
    assert stats["billing"]["issue"] == "unknown_price"
    assert stats["billing"]["notice_id"] == 17
    assert stats["routing_decision"] == {"mode": "named"}
    assert (stats["first"], stats["second"]) == (1, 2)
    assert stored_payload == (payload if privacy == "FULL" else None)


async def test_locally_run_image_batch_returns_and_books_the_same_price(database, image_models, monkeypatch):
    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
    from importlib import import_module
    from threading import Thread
    from types import SimpleNamespace
    from unittest.mock import AsyncMock

    from sqlalchemy import text

    from logos.auth import AuthContext
    from logos.batch_local import _run_line
    from logos.billing import provider_spend
    from logos.pipeline.context_resolver import ContextResolver, ExecutionContext
    from logos.pipeline.executor import Executor

    main = import_module("logos.main")

    db = database
    provider, chat, image, request, response = image_models
    team = db.session.execute(
        text("INSERT INTO teams(name) VALUES (:n) RETURNING id"), {"n": request["model"]}
    ).scalar_one()
    key = db.session.execute(
        text("INSERT INTO api_keys(name,key_value,team_id) VALUES (:n,:n,:team) RETURNING id"),
        {"n": request["model"], "team": team},
    ).scalar_one()
    db.session.execute(text("INSERT INTO team_provider_permissions VALUES (:t,:p)"), {"t": team, "p": provider})
    db.session.execute(
        text("INSERT INTO team_model_permissions(team_id,model_id) VALUES (:t,:m)"),
        [{"t": team, "m": model} for model in (chat, image)],
    )
    db.session.execute(
        text("UPDATE model_provider SET endpoint=:e WHERE model_id=:m AND provider_id=:p"),
        {"e": "https://provider.invalid/openai/deployments/test-image/images/generations", "m": image, "p": provider},
    )
    db.session.commit()

    class Provider(BaseHTTPRequestHandler):
        def do_POST(self):  # noqa: N802 - standard library handler
            assert self.headers["x-ms-oai-image-generation-deployment"] == "test-image"
            assert json.loads(self.rfile.read(int(self.headers["Content-Length"])))["model"] == request["model"]
            out = json.dumps(response).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(out)))
            self.end_headers()
            self.wfile.write(out)

    with ThreadingHTTPServer(("127.0.0.1", 0), Provider) as upstream:
        Thread(target=upstream.serve_forever, daemon=True).start()
        context = ExecutionContext(
            chat,
            provider,
            "test-cloud",
            "cloud",
            f"http://127.0.0.1:{upstream.server_port}/responses",
            "",
            "",
            request["model"],
            cloud_provider_type="azure",
        )

        async def route(**kwargs):
            assert [d["model_id"] for d in kwargs["deployments"]] == [chat]
            return await main._sync_response(
                context,
                kwargs["body"],
                kwargs["log_id"],
                provider,
                chat,
                None,
                {},
                is_async_job=True,
                request_path=kwargs["request_path"],
            )

        monkeypatch.setattr(main, "_execute_resource_mode", route)
        monkeypatch.setattr(main, "_context_resolver", ContextResolver(), raising=False)
        monkeypatch.setattr(main, "_pipeline", SimpleNamespace(executor=Executor()))
        monkeypatch.setattr(provider_spend, "check", AsyncMock(return_value=None))
        monkeypatch.setattr(
            main.write_queue, "get_write_queue", lambda: SimpleNamespace(enqueue=lambda f, *a, **k: f(*a, **k))
        )
        auth = AuthContext(request["model"], key, "test-key", "developer", team, None, None, "BILLING", {})
        try:
            row, failed = await _run_line({"custom_id": "local", "url": "/v1/responses", "body": request}, auth, {})
        finally:
            upstream.shutdown()
    assert not failed, row
    assert row["response"]["body"]["usage"]["cost"] == 0.012647
    record = db.session.execute(
        text("""
            SELECT le.model_id, (le.classification_statistics #>> '{billing,image_tool,model_id}')::int,
                   le.settled_cost_micro_cents,c.cost_micro_cents
            FROM log_entry le
            JOIN log_entry_cost c ON c.log_entry_id=le.id WHERE le.api_key_id=:key
        """),
        {"key": key},
    ).one()
    assert tuple(record) == (chat, image, 1264700, 1264700)
