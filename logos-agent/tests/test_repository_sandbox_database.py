"""PostgreSQL regression of linked-repository sessions: fork destination, grants, workspace moves.

Run with SECURITY_TEST_DATABASE_URL=postgresql+asyncpg://... against a test DB.
Every run uses and removes its own schema; application data is untouched.
"""

import asyncio
import os
import time
import uuid
from dataclasses import replace
from datetime import datetime, timezone
from pathlib import Path
from unittest.mock import AsyncMock
from xml.etree import ElementTree

import httpx
import pytest
from app import (
    analysis_triggers,
    controls,
    db,
    inference_settings,
    main,
    model_policy,
    repository_context,
    triggers,
    worker_store,
)
from app.auth import Principal
from app.schemas import SessionStatus
from fastapi import HTTPException
from sqlalchemy import text
from sqlalchemy.ext.asyncio import async_sessionmaker, create_async_engine

# Taken before the shared fixture stubs it for the tests without a database.
REAL_SESSION_MEMORY_MB = db.session_memory_mb
REAL_INFERENCE_SELECTION = db.agent_inference_selection
REAL_CLOUD_DEPLOYMENTS = db.agent_cloud_deployments
REAL_HAS_WAITING_REMOTE = db.has_waiting_remote_sessions
REAL_ENABLED_CODING = db.enabled_coding_repositories
REAL_NEXT_QUEUED = db.next_queued_session
REAL_SESSIONS_IN_STATUS = db.sessions_in_status
REAL_OWING_REPLACEMENT = db.sessions_owing_a_replacement

pytestmark = pytest.mark.skipif(
    not os.getenv("SECURITY_TEST_DATABASE_URL"), reason="PostgreSQL integration URL not set"
)


@pytest.fixture
async def database(monkeypatch):
    url = os.environ["SECURITY_TEST_DATABASE_URL"]
    schema = "sandbox_test_" + uuid.uuid4().hex
    admin = create_async_engine(url)
    async with admin.begin() as conn:
        await conn.execute(text(f"CREATE SCHEMA {schema}"))
    engine = create_async_engine(url, connect_args={"server_settings": {"search_path": schema}})
    factory = async_sessionmaker(engine)
    monkeypatch.setattr(db, "engine", lambda: engine)
    monkeypatch.setattr(db, "sessionmaker", lambda: db.worker_transaction.get() or factory)
    try:
        async with engine.begin() as conn:
            await conn.execute(text("CREATE TABLE teams (id SERIAL PRIMARY KEY, name text)"))
            await conn.execute(text("""CREATE TABLE team_repositories (
                id SERIAL PRIMARY KEY, team_id integer, repo_url text, repo_slug text, branch text, paths jsonb,
                automatic_workflow_analysis boolean NOT NULL DEFAULT TRUE,
                agent_enabled boolean NOT NULL DEFAULT TRUE, agent_instructions text, verification_command text,
                agent_egress_hosts jsonb NOT NULL DEFAULT '[]'::jsonb,
                agent_egress_unrestricted boolean NOT NULL DEFAULT FALSE,
                agent_may_comment boolean NOT NULL DEFAULT FALSE)"""))
            await conn.execute(text("""CREATE TABLE agent_workspaces (
                id SERIAL PRIMARY KEY, name text UNIQUE, base_branch text, volume_name text,
                created_by text, created_at timestamptz DEFAULT now(), ephemeral boolean DEFAULT FALSE,
                archived_at timestamptz)"""))
            await conn.execute(text("""CREATE TABLE agent_sessions (
                worker_id TEXT,
                id SERIAL PRIMARY KEY, workspace_id integer REFERENCES agent_workspaces(id),
                task text, model text, status text, created_by text, created_at timestamptz DEFAULT now(),
                inference_provider_id integer, inference_model_id integer, inference_base_url text,
                started_at timestamptz, finished_at timestamptz, exit_code integer, error text,
                container_id text, branch_name text, pr_url text, open_pull_request boolean,
                deploy_to_dev boolean, screenshot_paths jsonb, no_push boolean DEFAULT FALSE,
                trigger_kind text, trigger_ref text, trigger_title text, reply_target text, reaction_target text,
                priority integer, priority_reason text, environment_notes text,
                repo_url text, repo_slug text, team_repository_id integer, verification_command text,
                repo_base_branch text, push_repo_slug text, egress_token_hash text,
                memory_mb integer, memory_override_mb integer, memory_peak_bytes bigint, subagent_count integer,
                progress_percent integer, progress_active_s bigint, progress_reported_at timestamptz,
                active_seconds double precision NOT NULL DEFAULT 0, active_since timestamptz,
                tokens_in bigint, tokens_out bigint, cost_usd numeric)"""))
            await conn.execute(text("""CREATE TABLE agent_inference_settings (
                id integer PRIMARY KEY, mode text, model text, provider_id integer, model_id integer,
                provider_base_url text, updated_by text, updated_at timestamptz)"""))
            await conn.execute(text("""CREATE TABLE ai_workflow_analyses (
                id SERIAL PRIMARY KEY, team_id integer, team_repository_id integer, status text, source text,
                commit_sha text, error text, started_at timestamptz, finished_at timestamptz,
                automatically_queued boolean, agent_session_id integer)"""))
            await conn.execute(text("""CREATE UNIQUE INDEX one_pending_analysis
                ON ai_workflow_analyses(team_repository_id)
                WHERE status IN ('queued','running')"""))
            await conn.execute(text("""CREATE TABLE agent_events (
                id SERIAL PRIMARY KEY, session_id integer, kind text,
                ts timestamptz DEFAULT now(), payload jsonb NOT NULL DEFAULT '{}'::jsonb)"""))
            await conn.execute(text("CREATE INDEX agent_events_by_session ON agent_events (session_id, id)"))
            await conn.execute(text("""INSERT INTO team_repositories (team_id, repo_url, repo_slug, branch,
                agent_egress_hosts, agent_may_comment)
                VALUES (1, 'https://github.com/o/a', 'o/a', 'main', '["github.com"]', TRUE)"""))
            await conn.execute(text("""INSERT INTO agent_workspaces (name, base_branch, volume_name, created_by)
                VALUES ('ws', 'main', 'v', 'op')"""))
            migrations = Path(__file__).resolve().parents[2] / "logos-webservice/src/main/resources/liquibase/changelog"
            raw = await conn.get_raw_connection()
            await raw.driver_connection.execute(
                ElementTree.parse(migrations / "126_agent_workers.xml").find(".//{*}sql").text
            )
        yield engine
    finally:
        await engine.dispose()
        async with admin.begin() as conn:
            await conn.execute(text(f"DROP SCHEMA {schema} CASCADE"))
        await admin.dispose()


def _session(**overrides):
    values = dict(
        workspace_id=1,
        task="t",
        model=None,
        created_by="op",
        open_pull_request=True,
        deploy_to_dev=False,
        screenshot_paths=[],
        repo_url="https://github.com/o/a",
        repo_slug="o/a",
        team_repository_id=1,
        repo_base_branch="main",
    )
    values.update(overrides)
    return values


async def test_agent_discovery_does_not_offer_or_count_reserved_workers(database, monkeypatch):
    monkeypatch.setattr(
        model_policy, "settings", replace(model_policy.settings, internal_secret="test", default_model="")
    )
    async with database.begin() as conn:
        for ddl in (
            "CREATE TABLE models (id integer PRIMARY KEY, name text)",
            "CREATE TABLE providers (id integer PRIMARY KEY, provider_type text, reserved boolean NOT NULL)",
            "CREATE TABLE model_provider (model_id integer, provider_id integer)",
            "CREATE TABLE model_aliases (model_id integer, alias text)",
            "CREATE TABLE api_keys (internal_service text, is_active boolean)",
        ):
            await conn.execute(text(ddl))
        await conn.execute(text("INSERT INTO api_keys VALUES ('agent', true)"))
        await conn.execute(text("INSERT INTO models VALUES (1, 'shared-model'), (2, 'reserved-only')"))
        await conn.execute(text("INSERT INTO providers VALUES (10, 'logosnode', false), (20, 'logosnode', true)"))
        await conn.execute(text("INSERT INTO model_provider VALUES (1, 10), (1, 20), (2, 20)"))

    policy = await model_policy.load()

    assert policy.offered == ("shared-model",)
    assert not policy.allows("reserved-only")
    assert policy.lane("shared-model") == frozenset({("10", "1")})
    assert policy.lane() == policy.lane("shared-model")


async def test_the_fork_recorded_at_preparation_reaches_finalization(database):
    session_id = await db.create_session(**_session())
    await db.update_session(session_id, push_repo_slug="LogosOSSAgent/a")

    reloaded = await db.get_session(session_id)

    assert reloaded["push_repo_slug"] == "LogosOSSAgent/a"


async def test_the_published_base_fork_is_recovered_across_private_sessions(database):
    base = "logos/agent/ws/session-1"
    publisher = await db.create_session(**_session(branch=base))
    await db.update_session(publisher, status="succeeded", push_repo_slug="agent/a")
    private = await db.create_session(
        **_session(branch="logos/agent/ws/session-2", no_push=True, open_pull_request=False)
    )
    await db.update_session(private, status="succeeded")
    other_branch = await db.create_session(**_session(branch="logos/agent/ws/session-3"))
    await db.update_session(other_branch, status="succeeded", push_repo_slug="agent/latest")
    failed = await db.create_session(**_session(branch=base))
    await db.update_session(failed, status="failed", push_repo_slug="agent/failed")

    assert await db.published_checkout_fork(1, "O/A", base) == "agent/a"
    assert await db.published_checkout_fork(1, "o/a", base, has_publication_receipt=True) == "agent/failed"
    assert await db.published_checkout_fork(1, "o/b", base) is None
    assert await db.published_checkout_fork(2, "o/a", base) is None
    assert await db.published_checkout_fork(1, "o/a", "logos/agent/ws/session-2") is None


async def test_grants_follow_the_link_only_while_it_names_the_sessions_repository(database):
    session_id = await db.create_session(**_session())
    await db.update_session(session_id, status="running", egress_token_hash="h")

    assert (await db.sandbox_permissions(1, "o/a"))["agent_may_comment"] is True
    assert (await db.egress_grant(session_id))["hosts"] == ["github.com"]

    async with database.begin() as conn:
        await conn.execute(text("UPDATE team_repositories SET repo_slug = 'o/b' WHERE id = 1"))

    assert await db.sandbox_permissions(1, "o/a") == {
        "agent_egress_hosts": [],
        "agent_egress_unrestricted": False,
        "agent_may_comment": False,
    }
    assert (await db.egress_grant(session_id))["hosts"] == []


async def _seed_provider_privacy(database):
    path = Path(__file__).resolve().parents[2] / "logos-webservice/src/main/resources/liquibase/changelog"
    migration = (path / "095_team_privacy.xml").read_text()
    async with database.begin() as conn:
        await conn.execute(text("ALTER TABLE teams ADD COLUMN privacy_scope text"))
        await conn.execute(text("""CREATE TABLE providers (
            id integer, provider_type text, privacy_level text, eu_processing_verified boolean, base_url text,
            cloud_provider_type text, name text, auth_name text, auth_format text, api_key text)"""))
        await conn.execute(text("CREATE TABLE models (id integer, name text)"))
        await conn.execute(
            text("CREATE TABLE model_provider (provider_id integer, endpoint text, model_id integer, api_key text)")
        )
        await conn.execute(text("INSERT INTO teams VALUES (1, 'team', 'WORLDWIDE')"))
        await conn.execute(text("""INSERT INTO providers VALUES
            (3, 'cloud', 'CLOUD_NOT_IN_EU_BY_US_PROVIDER', FALSE, 'https://cloud.example',
                 'logos', 'Synthetic Logos', NULL, NULL, 'fake-key'),
            (4, 'cloud', 'CLOUD_IN_EU_BY_EU_PROVIDER', TRUE, 'https://cloud-eu.example',
                 'logos', 'Synthetic Logos EU', NULL, NULL, 'fake-key')"""))
        await conn.execute(text("INSERT INTO models VALUES (8, 'cloud-model')"))
        await conn.execute(text("INSERT INTO model_provider VALUES (3, NULL, 8, NULL), (4, NULL, 8, NULL)"))
        for name in ("provider_processing_privacy", "team_privacy_providers"):
            statement = f"CREATE VIEW {name}" + migration.split(f"CREATE VIEW {name}", 1)[1].split(";", 1)[0]
            await conn.execute(text(statement))


async def test_remote_agent_applies_live_team_privacy_view_and_never_upgrades_a_deleted_link_to_platform(database):
    await _seed_provider_privacy(database)
    assert await db.agent_cloud_allowed_for_repository(3, None, None)
    assert not await db.agent_cloud_allowed_for_repository(3, None, "o/a")
    assert not await db.agent_cloud_allowed_for_repository(3, 1, None)
    assert not await db.agent_cloud_allowed_for_repository(3, 1, "o/other")
    assert await db.agent_cloud_allowed_for_repository(3, 1, "O/A")
    async with database.begin() as conn:
        await conn.execute(text("UPDATE teams SET privacy_scope = 'EU' WHERE id = 1"))

    assert not await db.agent_cloud_allowed_for_repository(3, 1, "o/a")
    assert await db.agent_cloud_allowed_for_repository(4, 1, "o/a")

    async with database.begin() as conn:
        await conn.execute(text("UPDATE teams SET privacy_scope = 'LOCAL' WHERE id = 1"))
    assert not await db.agent_cloud_allowed_for_repository(4, 1, "o/a")

    async with database.begin() as conn:
        await conn.execute(text("UPDATE teams SET privacy_scope = 'WORLDWIDE' WHERE id = 1"))
        await conn.execute(text("UPDATE team_repositories SET agent_enabled = FALSE WHERE id = 1"))
    assert not await db.agent_cloud_allowed_for_repository(3, 1, "o/a")
    poller = analysis_triggers.AnalysisPoller()
    (link,) = await poller._links_needing_analysis()
    automatic_id = await poller._queue(link)
    assert automatic_id is not None

    # Coding is disabled, but the linked read-only analysis is independent.
    async def permitted(session_id):
        row = await db.get_session(session_id)
        return await db.agent_cloud_allowed_for_repository(
            3,
            row["team_repository_id"],
            row["repo_slug"],
            workflow_analysis=True,
            session_id=session_id,
        )

    assert await permitted(automatic_id)
    assert not await db.agent_cloud_allowed_for_repository(3, None, None, workflow_analysis=True)
    assert not await db.agent_cloud_allowed_for_repository(3, 1, "o/a", workflow_analysis=True, session_id=99)
    async with database.begin() as conn:
        await conn.execute(text("UPDATE team_repositories SET automatic_workflow_analysis = FALSE"))
        await conn.execute(text("UPDATE ai_workflow_analyses SET status = 'failed'"))
    assert not await permitted(automatic_id)
    manual_id = await db.create_session(**_session(trigger_kind="analysis", no_push=True), automatic_analysis=False)
    assert await permitted(manual_id)
    async with database.begin() as conn:
        await conn.execute(text("UPDATE agent_sessions SET no_push = FALSE WHERE id = :id"), {"id": manual_id})
    assert not await permitted(manual_id)
    async with database.begin() as conn:
        await conn.execute(text("UPDATE agent_sessions SET no_push = TRUE WHERE id = :id"), {"id": manual_id})
        await conn.execute(text("UPDATE teams SET privacy_scope = 'LOCAL'"))
    assert not await permitted(manual_id)
    async with database.begin() as conn:
        await conn.execute(text("DELETE FROM team_repositories WHERE id = 1"))
    assert not await permitted(manual_id)
    assert not await db.agent_cloud_allowed_for_repository(3, 1, "o/a")
    assert not await db.agent_cloud_allowed_for_repository(3, None, "o/a")


async def test_registry_cloud_settings_manual_queue_and_retries_fail_closed_on_retarget(database, monkeypatch):
    await _seed_provider_privacy(database)
    monkeypatch.setattr(db, "agent_inference_selection", REAL_INFERENCE_SELECTION)
    monkeypatch.setattr(db, "agent_cloud_deployments", REAL_CLOUD_DEPLOYMENTS)
    monkeypatch.setattr(db, "has_waiting_remote_sessions", REAL_HAS_WAITING_REMOTE)
    monkeypatch.setattr(model_policy, "_current", model_policy.ModelPolicy(detail="No local models"))
    monkeypatch.setitem(
        main.app.dependency_overrides,
        main.require_agent_operator,
        lambda: Principal("subject", "operator", frozenset({"logos_admin"})),
    )
    selection = {"mode": "cloud", "provider_id": 3, "model_id": 8}
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=main.app), base_url="http://test") as client:
        catalog = (await client.get("/inference-settings")).json()
        assert catalog["mode"] == "local" and catalog["cloud_selection_valid"]
        assert [row["provider_id"] for row in catalog["cloud_options"]] == [3, 4]
        assert not await db.has_waiting_remote_sessions()

        selected = await client.put("/inference-settings", json=selection)
        assert selected.status_code == 200
        assert selected.json()["cloud_selection_valid"]
        payload = {"workspace_id": 1, "task": "synthetic task"}
        accepted = await client.post("/sessions", json=payload)
        assert accepted.status_code == 202, accepted.text
        assert accepted.json()["inference_provider_id"] == 3
        for response in (selected, accepted):
            assert "https://" not in response.text
            assert "fake-key" not in response.text
        original = await db.get_session(accepted.json()["id"])
        assert original["inference_base_url"] == "https://cloud.example"
        assert await db.has_waiting_remote_sessions()
        assert await inference_settings.permits_pin(original)

        async with database.begin() as conn:
            await conn.execute(text("UPDATE providers SET base_url = 'https://new-cloud.example/v1/' WHERE id = 3"))
        assert (await client.get("/inference-settings")).json()["cloud_selection_valid"] is False
        assert (await client.post("/sessions", json=payload)).status_code == 409
        assert not await inference_settings.permits_pin(original)
        assert await inference_settings.automation_selection() is None

        reselected = await client.put("/inference-settings", json=selection)
        assert reselected.status_code == 200 and reselected.json()["cloud_selection_valid"]
        new_session = await client.post("/sessions", json=payload)
        assert new_session.status_code == 202, new_session.text
        new_pin = await db.get_session(new_session.json()["id"])
        assert new_pin["inference_base_url"] == "https://new-cloud.example/v1/"
        assert await inference_settings.permits_pin(new_pin)
        assert not await inference_settings.permits_pin(original)

        # A retry does not inherit the re-confirmed setting or contact the
        # new domain. It keeps the original already-stale endpoint pin.
        retry = await db.create_session(**_session(repo_slug=None), retry_inference_session_id=original["id"])
        retry_pin = await db.get_session(retry)
        assert retry_pin["inference_base_url"] == original["inference_base_url"]
        assert not await inference_settings.permits_pin(retry_pin)


@pytest.mark.parametrize(
    "scenario,expected_kinds",
    [
        ("cloud-only", {"issue", "analysis"}),
        ("platform-cloud-only", {"issue", "analysis"}),
        ("cloud-nightly", {"issue", "analysis"}),
        ("legacy-local", {"issue", "analysis"}),
        ("pinned-local", {"issue", "analysis"}),
        ("no-local", set()),
        ("unapproved-cloud", set()),
        ("retargeted-cloud", set()),
        ("wrong-model", set()),
        ("invalid-credential", set()),
        ("privacy-local", set()),
        ("analysis-opt-out", {"issue"}),
        ("coding-opt-out", {"analysis"}),
        ("settings-changed", set()),
    ],
)
async def test_automatic_pollers_admit_only_the_selected_permitted_inference(
    database, monkeypatch, scenario, expected_kinds
):
    await _seed_provider_privacy(database)
    monkeypatch.setattr(db, "agent_inference_selection", REAL_INFERENCE_SELECTION)
    monkeypatch.setattr(db, "enabled_coding_repositories", REAL_ENABLED_CODING)
    monkeypatch.setattr(db, "agent_cloud_deployments", REAL_CLOUD_DEPLOYMENTS)
    monkeypatch.setattr(
        analysis_triggers, "settings", replace(analysis_triggers.settings, analysis_nightly_hour_utc=-1)
    )
    local_available = scenario in {
        "legacy-local",
        "pinned-local",
        "unapproved-cloud",
        "wrong-model",
        "invalid-credential",
    }
    if not local_available:
        monkeypatch.setattr(model_policy, "_current", model_policy.ModelPolicy(detail="No local models"))
    monkeypatch.setattr(controls, "current", AsyncMock(return_value=controls.Controls()))
    async with database.begin() as conn:
        if scenario == "pinned-local":
            await conn.execute(
                text("INSERT INTO agent_inference_settings (id, mode, model) VALUES (1, 'local', 'local-model')")
            )
        elif scenario not in {"legacy-local", "no-local"}:
            model = "wrong" if scenario == "wrong-model" else "cloud-model"
            await conn.execute(
                text("""
                    INSERT INTO agent_inference_settings (id, mode, model, provider_id, model_id, provider_base_url)
                    VALUES (1, 'cloud', :model, 3, 8, 'https://cloud.example')
                    """),
                {"model": model},
            )
        if scenario == "unapproved-cloud":
            await conn.execute(text("UPDATE providers SET cloud_provider_type = 'openai' WHERE id = 3"))
        if scenario == "retargeted-cloud":
            await conn.execute(text("UPDATE providers SET base_url = 'https://different.example' WHERE id = 3"))
        if scenario == "cloud-nightly":
            await conn.execute(text("""
                INSERT INTO ai_workflow_analyses (team_id, team_repository_id, status, commit_sha, finished_at)
                VALUES (1, 1, 'succeeded', repeat('a', 40), now() - interval '31 days')
                """))
        if scenario == "invalid-credential":
            await conn.execute(text("UPDATE providers SET auth_name = 'x-api-key' WHERE id = 3"))
        if scenario == "privacy-local":
            await conn.execute(text("UPDATE teams SET privacy_scope = 'LOCAL'"))
        if scenario == "analysis-opt-out":
            await conn.execute(text("UPDATE team_repositories SET automatic_workflow_analysis = FALSE"))
        if scenario == "coding-opt-out":
            await conn.execute(text("UPDATE team_repositories SET agent_enabled = FALSE"))

    coding = triggers.TriggerPoller()
    analysis = analysis_triggers.AnalysisPoller()

    async def candidates(_now):
        platform = repository_context.current() is None
        if platform != (scenario == "platform-cloud-only"):
            return []
        return [{"ref": "issue-812", "task": "Synthetic assigned issue", "kind": "issue"}]

    # Only GitHub discovery/notification is simulated. Workspaces, the saved
    # selection, privacy views, and queue writes all use PostgreSQL.
    monkeypatch.setattr(coding, "_candidates", candidates)
    monkeypatch.setattr(coding, "_mark_comments_scanned", AsyncMock())
    monkeypatch.setattr(coding, "_acknowledge", AsyncMock())
    if scenario == "cloud-nightly":
        monkeypatch.setattr(analysis, "_nightly_due", lambda _now: True)
        monkeypatch.setattr(analysis_triggers.github, "branch_head", AsyncMock(return_value="b" * 40))
        monkeypatch.setattr(analysis_triggers.github, "stable_releases", AsyncMock(return_value=[]))
    changed_after_preflight = []
    if scenario == "settings-changed":
        free_workspace = coding._free_workspace
        ensure_workspace = analysis._ensure_workspace

        async def change_selection():
            async with database.begin() as conn:
                await conn.execute(
                    text("UPDATE agent_inference_settings SET model = 'other-model', provider_id = 4, model_id = 9")
                )

        async def original_selection():
            async with database.begin() as conn:
                await conn.execute(
                    text("UPDATE agent_inference_settings SET model = 'cloud-model', provider_id = 3, model_id = 8")
                )

        async def change_after_free(**kwargs):
            workspace = await free_workspace(**kwargs)
            await change_selection()
            changed_after_preflight.append("coding")
            return workspace

        async def change_after_ensure(*args):
            workspace = await ensure_workspace(*args)
            await change_selection()
            changed_after_preflight.append("analysis")
            return workspace

        monkeypatch.setattr(coding, "_free_workspace", change_after_free)
        monkeypatch.setattr(analysis, "_ensure_workspace", change_after_ensure)

    coding_ids = await coding.poll_once()
    if scenario == "settings-changed":
        await original_selection()
    analysis_ids = await analysis.poll_once()
    if scenario == "settings-changed":
        assert changed_after_preflight == ["coding", "analysis"]
    rows = await db.list_sessions()
    assert {row["trigger_kind"] for row in rows} == expected_kinds, coding.status()["last_error"]
    assert set(coding_ids + analysis_ids) == {row["id"] for row in rows}
    assert coding._acknowledge.await_count == len(coding_ids)
    for row in rows:
        pin = row["model"], row["inference_provider_id"], row["inference_model_id"], row["inference_base_url"]
        if scenario == "legacy-local":
            assert pin == (None, None, None, None)
        elif scenario == "pinned-local":
            assert pin == ("local-model", None, None, None)
        else:
            assert pin == ("cloud-model", 3, 8, "https://cloud.example")
        platform_issue = scenario == "platform-cloud-only" and row["trigger_kind"] == "issue"
        assert row["team_repository_id"] == (None if platform_issue else 1)
        assert row["status"] == "queued"
        if row["trigger_kind"] == "analysis":
            if scenario == "cloud-nightly":
                assert row["workflow_analysis_target"]["sha"] == "b" * 40
                assert row["workflow_analysis_target"]["kind"] == "branch"
            assert row["no_push"]
            async with database.begin() as conn:
                assert await conn.scalar(
                    text("SELECT automatically_queued FROM ai_workflow_analyses WHERE agent_session_id = :id"),
                    {"id": row["id"]},
                )


async def test_unrestricted_access_follows_the_link_only_while_it_names_the_sessions_repository(database):
    session_id = await db.create_session(**_session())
    await db.update_session(session_id, status="running", egress_token_hash="h")
    assert (await db.egress_grant(session_id))["unrestricted"] is False

    async with database.begin() as conn:
        await conn.execute(text("UPDATE team_repositories SET agent_egress_unrestricted = TRUE WHERE id = 1"))

    assert (await db.sandbox_permissions(1, "o/a"))["agent_egress_unrestricted"] is True
    assert (await db.egress_grant(session_id))["unrestricted"] is True

    async with database.begin() as conn:
        await conn.execute(text("UPDATE team_repositories SET repo_slug = 'o/b' WHERE id = 1"))

    assert (await db.sandbox_permissions(1, "o/a"))["agent_egress_unrestricted"] is False
    assert (await db.egress_grant(session_id))["unrestricted"] is False


async def test_an_idle_workspace_moves_to_the_new_repositorys_branch(database):
    await db.create_session(**_session(repo_slug=None, repo_url=None, team_repository_id=None))
    async with database.begin() as conn:
        await conn.execute(text("UPDATE agent_sessions SET status = 'succeeded'"))

    await db.create_session(**_session(repo_base_branch="develop"), point_workspace_at="develop")

    assert (await db.get_workspace(1))["base_branch"] == "develop"


async def test_two_requests_for_different_repositories_cannot_share_an_idle_workspace(database):
    first = db.create_session(**_session(), point_workspace_at="main")
    second = db.create_session(
        **_session(repo_slug=None, repo_url=None, team_repository_id=None), point_workspace_at="trunk"
    )

    results = await asyncio.gather(first, second, return_exceptions=True)

    assert sum(isinstance(result, int) for result in results) == 1
    assert sum(isinstance(result, db.WorkspaceBusy) for result in results) == 1


async def test_a_retry_cannot_join_a_workspace_busy_with_another_repository(database):
    await db.create_session(**_session(repo_slug="o/b", repo_url="https://github.com/o/b"))

    with pytest.raises(db.WorkspaceBusy):
        await db.create_session(**_session())


async def test_reserved_memory_counts_sessions_that_hold_a_container(database):
    holding = []
    for status in ("starting", "running", "paused", "finalizing", "queued", "succeeded"):
        session_id = await db.create_session(**_session(repo_slug=None, repo_url=None, team_repository_id=None))
        async with database.begin() as conn:
            await conn.execute(
                text("UPDATE agent_sessions SET status = :s WHERE id = :i"), {"s": status, "i": session_id}
            )
        holding.append(session_id)
    await db.update_session(holding[0], memory_mb=2048)

    # starting 2048 + running, paused and finalizing at the default of 1024.
    assert await db.reserved_memory_mb(1024) == 2048 + 3 * 1024


async def _queued_job(database, *, automatic=False, priority=50, branch=None):
    async with database.begin() as conn:
        workspace = (
            await conn.execute(
                text("INSERT INTO agent_workspaces (name) VALUES (:name) RETURNING id"), {"name": uuid.uuid4().hex}
            )
        ).scalar_one()
        return (
            await conn.execute(
                text("""
                    INSERT INTO agent_sessions (workspace_id, status, trigger_ref, priority, branch_name)
                    VALUES (:workspace, 'queued', :trigger, :priority, :branch) RETURNING id
                    """),
                {
                    "workspace": workspace,
                    "trigger": uuid.uuid4().hex if automatic else None,
                    "priority": priority,
                    "branch": branch,
                },
            )
        ).scalar_one()


@pytest.mark.parametrize("ceiling", [0, 1, 2])
async def test_automatic_work_can_fill_but_not_exceed_the_shared_ceiling(database, ceiling):
    queued = [await _queued_job(database, automatic=True) for _ in range(3)]

    results = await asyncio.gather(*(db.claim_session(job, max_active=ceiling) for job in queued))

    assert sum(row is not None for row in results) == ceiling
    assert len(await REAL_SESSIONS_IN_STATUS(db.SessionStatus.STARTING)) == ceiling


async def test_worker_profile_is_rechecked_when_the_claim_commits(database):
    unrelated = await _queued_job(database, automatic=True)
    job = await _queued_job(database)
    assert (await REAL_NEXT_QUEUED(manual_jobs_only=True))["id"] == job
    async with database.begin() as conn:
        await conn.execute(text("UPDATE agent_sessions SET reply_target='issue-5' WHERE id=:id"), {"id": job})
    assert await REAL_NEXT_QUEUED(manual_jobs_only=True) is None
    assert await db.claim_session(job, manual_jobs_only=True) is None
    assert await db.claim_session(unrelated, manual_jobs_only=True) is None
    assert (await db.get_session(job))["status"] == "queued"
    assert (await db.claim_session(job))["status"] == "starting"


async def test_ordinary_repository_worker_claim_rechecks_the_job_kind(database):
    job = await _queued_job(database, automatic=True)
    async with database.begin() as conn:
        await conn.execute(text("UPDATE agent_sessions SET trigger_kind='issue' WHERE id=:id"), {"id": job})
    assert (await REAL_NEXT_QUEUED(repository_jobs_only=True))["id"] == job
    async with database.begin() as conn:
        await conn.execute(text("UPDATE agent_sessions SET trigger_kind='unrecognized' WHERE id=:id"), {"id": job})
    assert await REAL_NEXT_QUEUED(repository_jobs_only=True) is None
    assert await db.claim_session(job, repository_jobs_only=True) is None
    async with database.begin() as conn:
        await conn.execute(
            text("UPDATE agent_sessions SET trigger_kind='analysis', no_push=true WHERE id=:id"), {"id": job}
        )
    assert (await db.claim_session(job, repository_jobs_only=True))["id"] == job


@pytest.mark.parametrize("kind", ["security-fleet", "security-analysis", "security-fix"])
async def test_registered_audit_profiles_keep_their_publication_boundaries(database, kind):
    job = await _queued_job(database, automatic=True)
    async with database.begin() as conn:
        await conn.execute(
            text("""UPDATE agent_sessions SET trigger_kind=:kind, no_push=:read_only, open_pull_request=:publish,
                repo_slug='example/project', repo_url='https://github.com/example/project.git' WHERE id=:id"""),
            {"id": job, "kind": kind, "read_only": kind != "security-fix", "publish": kind == "security-fix"},
        )
    assert (await REAL_NEXT_QUEUED(repository_jobs_only=True))["id"] == job
    async with database.begin() as conn:
        await conn.execute(
            text("UPDATE agent_sessions SET repo_url='https://github.com/other/project.git' WHERE id=:id"), {"id": job}
        )
    assert await REAL_NEXT_QUEUED(repository_jobs_only=True) is None
    async with database.begin() as conn:
        await conn.execute(
            text("""UPDATE agent_sessions SET repo_url='https://github.com/example/project.git',
                   deploy_to_dev=true WHERE id=:id"""),
            {"id": job},
        )
    assert await db.claim_session(job, repository_jobs_only=True) is None


async def test_a_manual_arrival_wins_the_next_free_slot_without_displacing_running_work(database):
    first = await _queued_job(database, automatic=True, priority=100)
    assert await db.claim_session(first, max_active=2)
    await db.update_session(first, status="running")
    automated = await _queued_job(database, automatic=True, priority=100)
    assert (await REAL_NEXT_QUEUED())["id"] == automated

    manual = await _queued_job(database, priority=1)
    assert await db.claim_session(automated, max_active=2) is None
    assert (await REAL_NEXT_QUEUED())["id"] == manual
    assert await db.claim_session(manual, max_active=2)
    assert await db.claim_session(automated, max_active=2) is None
    assert (await db.get_session(first))["status"] == "running"
    assert (await db.get_session(automated))["status"] == "queued"


async def test_a_branch_blocked_manual_job_does_not_keep_the_other_slot_idle(database):
    first = await _queued_job(database, automatic=True, branch="shared")
    assert await db.claim_session(first, max_active=2)
    await db.update_session(first, status="running")
    manual = await _queued_job(database, branch="shared")
    automated = await _queued_job(database, automatic=True, branch="independent")

    assert (await REAL_NEXT_QUEUED())["id"] == automated
    assert await db.claim_session(automated, max_active=2)
    assert (await db.get_session(manual))["status"] == "queued"


async def test_the_claim_records_the_memory_of_the_session(database):
    session_id = await db.create_session(**_session(repo_slug=None, repo_url=None, team_repository_id=None))

    claimed = await db.claim_session(session_id, max_active=1, memory_mb=2048)

    assert claimed["status"] == "starting"
    assert claimed["memory_mb"] == 2048
    assert await REAL_SESSION_MEMORY_MB(session_id) == 2048
    assert await db.reserved_memory_mb(4096) == 2048


async def test_manual_memory_override_survives_queuing_and_counts_only_at_claim(database):
    manual = await db.create_session(**_session(memory_override_mb=6144))
    queued = await REAL_NEXT_QUEUED()
    assert queued["id"] == manual
    assert queued["memory_override_mb"] == 6144
    assert (await db.get_session(manual))["memory_mb"] is None
    assert await db.reserved_memory_mb(1024) == 0

    claimed = await db.claim_session(manual, max_active=2, memory_mb=queued["memory_override_mb"])
    assert claimed["memory_mb"] == claimed["memory_override_mb"] == 6144
    assert await db.reserved_memory_mb(1024) == 6144


async def test_claims_in_two_transactions_cannot_overcommit_the_memory_budget(database):
    manual1, manual2 = await _queued_job(database), await _queued_job(database)
    limits = dict(max_active=2, memory_mb=6144, memory_budget_mb=8192, legacy_default_mb=4096)
    claims = await asyncio.gather(db.claim_session(manual1, **limits), db.claim_session(manual2, **limits))
    assert sum(claim is not None for claim in claims) == 1
    assert await db.reserved_memory_mb(4096) == 6144
    deferred = manual1 if claims[0] is None else manual2
    assert (await db.get_session(deferred))["status"] == "queued"
    assert await db.claim_session(deferred, **{**limits, "memory_mb": 2048})
    assert await db.reserved_memory_mb(4096) == 8192


async def test_a_cancellation_can_only_transfer_the_reservation_it_read(database):
    session_id = await db.create_session(**_session(repo_slug=None, repo_url=None, team_repository_id=None))
    queued = await db.get_session(session_id)
    await db.claim_session(session_id, memory_mb=4096)

    assert not await db.transition_session(
        session_id, db.SessionStatus.CANCELLED, expected_status=db.SessionStatus(queued["status"])
    )
    assert await db.reserved_memory_mb(1024) == 4096
    assert await db.transition_session(
        session_id, db.SessionStatus.CANCELLED, expected_status=db.SessionStatus.STARTING
    )
    assert await db.reserved_memory_mb(1024) == 0


async def test_peak_is_nullable_and_only_increases_across_sessions_and_status_changes(database):
    session_id = await db.create_session(**_session())
    assert (await db.get_session(session_id))["memory_peak_bytes"] is None
    await asyncio.gather(db.record_memory_peaks({session_id: 2**32}), db.record_memory_peaks({session_id: 100}))
    await db.update_session(session_id, status="succeeded")
    assert (await db.list_sessions())[0]["memory_peak_bytes"] == 2**32


async def test_automatic_analysis_rechecks_opt_out_after_selection_and_before_attach(database):
    poller = analysis_triggers.AnalysisPoller()
    (link,) = await poller._links_needing_analysis()
    async with database.begin() as conn:
        await conn.execute(text("UPDATE team_repositories SET automatic_workflow_analysis = FALSE WHERE id = 1"))
    with pytest.raises(ValueError, match="automatic workflow analysis"):
        await db.create_session(**_session(), automatic_analysis=True)
    assert await db.list_sessions() == []
    assert await poller._queue(link) is None
    assert await poller._links_needing_analysis() == []
    async with database.begin() as conn:
        await conn.execute(
            text("INSERT INTO ai_workflow_analyses (team_repository_id, status) VALUES (1, 'succeeded')")
        )
    assert await poller._links_for_nightly() == []
    async with database.begin() as conn:
        await conn.execute(text("UPDATE team_repositories SET automatic_workflow_analysis = TRUE WHERE id = 1"))
    (nightly,) = await poller._links_for_nightly()
    session_id = await poller._queue(nightly)
    assert session_id is not None
    async with database.begin() as conn:
        assert (
            await conn.scalar(text("SELECT agent_session_id FROM ai_workflow_analyses WHERE automatically_queued"))
            == session_id
        )


async def test_failed_analysis_retry_honors_opt_out_and_attaches_cancellable_analysis(database, monkeypatch):
    from unittest.mock import AsyncMock

    from app.sessions import SessionManager

    manager = SessionManager()
    monkeypatch.setattr(manager, "request_scheduler_pass", lambda: None)
    monkeypatch.setattr(db, "add_event", AsyncMock())
    poller = analysis_triggers.AnalysisPoller()
    (link,) = await poller._links_needing_analysis()
    parent_id = await poller._queue(link)
    await db.update_session(parent_id, status="failed")
    parent = await db.get_session(parent_id)
    async with database.begin() as conn:
        await conn.execute(text("UPDATE team_repositories SET automatic_workflow_analysis = FALSE"))
    assert await manager.take_up_again(parent) is None
    assert len(await db.list_sessions()) == 1
    async with database.begin() as conn:
        await conn.execute(text("UPDATE team_repositories SET automatic_workflow_analysis = TRUE"))
    retry = await manager.take_up_again(parent)
    assert retry and retry != parent_id
    assert await poller._queue(link) is None
    async with database.begin() as conn:
        rows = (
            await conn.execute(
                text("SELECT agent_session_id, status, automatically_queued " "FROM ai_workflow_analyses ORDER BY id")
            )
        ).all()
        assert rows == [(parent_id, "failed", True), (retry, "queued", True)]


@pytest.mark.parametrize("automatic", [True, False])
async def test_recovery_preserves_original_analysis_provenance_while_opted_out(database, monkeypatch, automatic):
    from datetime import datetime, timedelta, timezone
    from unittest.mock import AsyncMock

    from app.sessions import SessionManager

    now = datetime.now(timezone.utc)
    parent = await db.create_session(
        **_session(trigger_kind="analysis", trigger_ref="team-repository:1"), automatic_analysis=automatic
    )
    await db.update_session(parent, status="failed", finished_at=now)
    async with database.begin() as conn:
        await conn.execute(text("UPDATE team_repositories SET automatic_workflow_analysis = FALSE"))
    manager = SessionManager()
    monkeypatch.setattr(manager, "request_scheduler_pass", lambda: None)
    monkeypatch.setattr(db, "add_event", AsyncMock())
    pending = await REAL_OWING_REPLACEMENT(max_attempts=3, since=now - timedelta(hours=1))
    assert [row["id"] for row in pending] == ([] if automatic else [parent])
    retry = await manager.take_up_again(await db.get_session(parent))
    if automatic:
        assert retry is None
    else:
        assert retry is not None
        async with database.begin() as conn:
            assert (
                await conn.scalar(
                    text("SELECT automatically_queued FROM ai_workflow_analyses " "WHERE agent_session_id = :sid"),
                    {"sid": retry},
                )
                is False
            )


async def test_activity_clock_freezes_and_metadata_survives_reread_and_out_of_order_writes(
    database, monkeypatch, tmp_path
):
    from app import sessions

    monkeypatch.setattr(sessions, "artifact_dir", lambda _: tmp_path)
    sid = await db.create_session(**_session())
    await db.claim_session(sid, memory_mb=2048)
    await db.transition_session(sid, db.SessionStatus.RUNNING)
    async with database.begin() as conn:
        await conn.execute(
            text("UPDATE agent_sessions SET active_since = now() - interval '20 minutes' WHERE id = :id"), {"id": sid}
        )
    await db.transition_session(sid, db.SessionStatus.PAUSED)
    paused = await db.get_session(sid)
    assert 1199 < paused["active_seconds"] < 1202 and paused["active_since"] is None
    import json
    import time

    stamp = time.time_ns() // 1000
    path = tmp_path / "activity.json"
    path.write_text(
        json.dumps(dict(subagent_count=2, progress_percent=40, progress_active_s=1200, progress_reported_us=stamp))
    )
    await sessions.SessionManager()._collect_activity(sid)
    path.write_text(
        json.dumps(dict(subagent_count=1, progress_percent=20, progress_active_s=600, progress_reported_us=stamp - 100))
    )
    await sessions.SessionManager()._collect_activity(sid)
    await db.transition_session(sid, db.SessionStatus.RUNNING)
    assert (await db.get_session(sid))["active_since"]
    await db.transition_session(sid, db.SessionStatus.FINALIZING)
    await db.transition_session(sid, db.SessionStatus.SUCCEEDED)
    row = (await db.list_sessions())[0]
    assert (row["subagent_count"], row["progress_percent"], row["progress_active_s"]) == (2, 40, 1200)
    assert row["active_since"] is None


async def test_nightly_entry_point_pins_published_release_per_link_session(database, monkeypatch):
    from unittest.mock import AsyncMock

    from app import github
    from app.analysis_cadence import link_scope

    last, branch, release = "a" * 40, "b" * 40, "c" * 40
    async with database.begin() as conn:
        cycle = await conn.scalar(
            text("""
            INSERT INTO ai_workflow_analyses (team_repository_id, team_id, status, commit_sha, finished_at)
            VALUES (1, 1, 'succeeded', :last, now() - interval '1 day') RETURNING id
            """),
            {"last": last},
        )

    older = {"id": 1, "tag_name": "v1", "draft": False, "prerelease": False, "published_at": "2025-01-01T00:00:00Z"}
    candidate = {
        "id": 2,
        "tag_name": "v2",
        "draft": False,
        "prerelease": True,
        "published_at": datetime.now(timezone.utc).isoformat(),
    }
    monkeypatch.setattr(github, "_get_all_bounded", AsyncMock(return_value=([candidate, older], False)))
    monkeypatch.setattr(github, "branch_head", AsyncMock(return_value=branch))
    resolve = AsyncMock(return_value=release)
    monkeypatch.setattr(github, "release_commit", resolve)
    monkeypatch.setattr(github, "commit_is_ancestor", AsyncMock(side_effect=lambda repo, old, new: new == branch))
    poller = analysis_triggers.AnalysisPoller()
    monkeypatch.setattr(poller, "_nightly_due", lambda _: True)

    assert await poller.poll_once() == []
    resolve.assert_not_awaited()
    candidate["prerelease"] = False
    (sid,) = await poller.poll_once()
    resolve.assert_awaited_once_with("o/a", "v2")
    resolve.return_value = branch  # A retag must not change a queued analysis.
    session = await db.get_session(sid)
    assert session["workflow_analysis_target"] == {
        "sha": release,
        "scope": link_scope({"repo_slug": "o/a", "branch": "main"}),
        "cycle": str(cycle),
    }
    assert session["repo_base_branch"] == "main"
    assert session["no_push"]
    assert await poller.poll_once() == []


async def test_nightly_fallback_ages_from_success_not_skips_and_bounds_failed_attempts(database, monkeypatch):
    from unittest.mock import AsyncMock

    from app import github

    last, branch = "a" * 40, "b" * 40
    async with database.begin() as conn:
        await conn.execute(
            text("""
                INSERT INTO ai_workflow_analyses (team_repository_id, team_id, status, commit_sha, finished_at)
                VALUES (1, 1, 'succeeded', :last, now() - interval '31 days'), (1, 1, 'skipped', :branch, now())
                """),
            {"last": last, "branch": branch},
        )

    monkeypatch.setattr(github, "stable_releases", AsyncMock(return_value=None))
    monkeypatch.setattr(github, "branch_head", AsyncMock(return_value=branch))
    poller = analysis_triggers.AnalysisPoller()
    monkeypatch.setattr(poller, "_nightly_due", lambda _: True)
    attempted = []
    for _ in range(3):
        (sid,) = await poller.poll_once()
        attempted.append(sid)
        session = await db.get_session(sid)
        assert session["workflow_analysis_target"]["sha"] == branch
        async with database.begin() as conn:
            await conn.execute(text("UPDATE agent_sessions SET status = 'failed' WHERE id = :sid"), {"sid": sid})
            await conn.execute(
                text("UPDATE ai_workflow_analyses SET status = 'failed' WHERE agent_session_id = :sid"), {"sid": sid}
            )
    assert len(set(attempted)) == 3
    assert await poller.poll_once() == []


async def test_due_branch_rollback_queues_historical_sha_without_replaying_its_release(database, monkeypatch):
    from unittest.mock import AsyncMock

    from app import github
    from app.analysis_cadence import link_scope

    commit_a, commit_b = "a" * 40, "b" * 40
    link = {"repo_slug": "o/a", "branch": "main", "paths": None}
    scope = link_scope(link)
    async with database.begin() as conn:
        await conn.execute(
            text("""
                INSERT INTO ai_workflow_analyses (team_repository_id, team_id, status, commit_sha, finished_at)
                VALUES (1, 1, 'succeeded', :a, now() - interval '40 days'),
                       (1, 1, 'succeeded', :b, now() - interval '29 days')
                """),
            {"a": commit_a, "b": commit_b},
        )

    def launch(target):
        return db.create_session(
            **_session(trigger_kind="analysis", no_push=True),
            automatic_analysis=True,
            workflow_analysis_target=target,
        )

    async with database.begin() as conn:
        cycle = await conn.scalar(text("SELECT id FROM ai_workflow_analyses WHERE commit_sha = :b"), {"b": commit_b})
    release = {"sha": commit_a, "scope": scope, "cycle": str(cycle)}
    fallback = {**release, "kind": "branch"}
    with pytest.raises(ValueError, match="already covered"):
        await launch(release)
    with pytest.raises(ValueError, match="not due"):
        await launch(fallback)

    # B is still the latest successful analysis; it has now aged past the
    # fallback interval, and the linked branch was rolled back to A.
    async with database.begin() as conn:
        await conn.execute(
            text("UPDATE ai_workflow_analyses SET finished_at = now() - interval '31 days' WHERE commit_sha = :b"),
            {"b": commit_b},
        )

    monkeypatch.setattr(github, "stable_releases", AsyncMock(return_value=None))
    monkeypatch.setattr(github, "branch_head", AsyncMock(return_value=commit_a))
    poller = analysis_triggers.AnalysisPoller()
    monkeypatch.setattr(poller, "_nightly_due", lambda _: True)

    (sid,) = await poller.poll_once()
    assert (await db.get_session(sid))["workflow_analysis_target"] == fallback
    assert await poller.poll_once() == []


async def test_branch_reversion_gets_new_retry_cycle_after_historical_third_attempt_success(database, monkeypatch):
    from unittest.mock import AsyncMock

    from app import github
    from app.sessions import SessionManager

    a, b, c = (character * 40 for character in "abc")
    async with database.begin() as conn:
        await conn.execute(
            text("""
                INSERT INTO ai_workflow_analyses (team_repository_id, team_id, status, commit_sha, finished_at)
                VALUES (1, 1, 'succeeded', :c, now() - interval '92 days')
                """),
            {"c": c},
        )

    async def finish(sid, *, sha=None, age=0):
        state = "succeeded" if sha else "failed"
        async with database.begin() as conn:
            await conn.execute(
                text("UPDATE agent_sessions SET status = :state WHERE id = :sid"), {"sid": sid, "state": state}
            )
            await conn.execute(
                text("""
                    UPDATE ai_workflow_analyses SET status = :state, commit_sha = :sha,
                           finished_at = now() - make_interval(days => :age)
                     WHERE agent_session_id = :sid
                    """),
                {"sid": sid, "state": state, "sha": sha, "age": age},
            )

    head = AsyncMock(return_value=a)
    monkeypatch.setattr(github, "stable_releases", AsyncMock(return_value=None))
    monkeypatch.setattr(github, "branch_head", head)
    poller = analysis_triggers.AnalysisPoller()
    monkeypatch.setattr(poller, "_nightly_due", lambda _: True)

    first_a_ref = None
    for attempt in range(3):
        (sid,) = await poller.poll_once()
        first_a_ref = (await db.get_session(sid))["trigger_ref"]
        await finish(sid, sha=a if attempt == 2 else None, age=62)

    head.return_value = b
    (sid,) = await poller.poll_once()
    await finish(sid, sha=b, age=31)

    head.return_value = a
    results = await asyncio.gather(poller.poll_once(), poller.poll_once())
    (sid,) = [item for batch in results for item in batch]
    current = await db.get_session(sid)
    assert current["workflow_analysis_target"]["sha"] == a
    current_ref = current["trigger_ref"]
    assert current_ref != first_a_ref
    await finish(sid)

    runner = SessionManager()
    monkeypatch.setattr(runner, "request_scheduler_pass", lambda: None)
    monkeypatch.setattr(db, "add_event", AsyncMock())
    retried = await runner.take_up_again(await db.get_session(sid))
    assert retried is not None
    assert (await db.get_session(retried))["trigger_ref"] == current_ref
    await finish(retried)

    (last_attempt,) = await poller.poll_once()
    assert (await db.get_session(last_attempt))["trigger_ref"] == current_ref
    await finish(last_attempt)
    assert await db.attempts_for_trigger(first_a_ref) == await db.attempts_for_trigger(current_ref) == 3
    assert await runner.take_up_again(await db.get_session(last_attempt)) is None
    assert await poller.poll_once() == []


@pytest.mark.parametrize("when", ["release lookup", "automatic retry"])
async def test_newer_manual_success_invalidates_release_admission_and_automatic_retry(database, monkeypatch, when):
    from datetime import datetime, timezone
    from unittest.mock import AsyncMock

    from app import github
    from app.sessions import SessionManager

    a, c, d = (character * 40 for character in "acd")
    async with database.begin() as conn:
        await conn.execute(
            text("""
                INSERT INTO ai_workflow_analyses (team_repository_id, team_id, status, commit_sha, finished_at)
                VALUES (1, 1, 'succeeded', :head, now())
                """),
            {"head": a},
        )

    async def finish(sid, *, sha=None):
        state = "succeeded" if sha else "failed"
        async with database.begin() as conn:
            await conn.execute(
                text("UPDATE agent_sessions SET status = :state WHERE id = :sid"), {"sid": sid, "state": state}
            )
            await conn.execute(
                text("""
                    UPDATE ai_workflow_analyses SET status = :state, commit_sha = :sha, finished_at = now()
                     WHERE agent_session_id = :sid
                    """),
                {"sid": sid, "state": state, "sha": sha},
            )

    async def start_manual():
        return await db.create_session(**_session(trigger_kind="analysis", no_push=True), automatic_analysis=False)

    async def lookup(*_args):
        if when == "release lookup":
            await finish(await start_manual(), sha=d)
        return c

    releases = AsyncMock(return_value=[])
    monkeypatch.setattr(github, "stable_releases", releases)
    monkeypatch.setattr(github, "branch_head", AsyncMock(return_value=d))
    monkeypatch.setattr(github, "release_commit", lookup)
    monkeypatch.setattr(github, "commit_is_ancestor", AsyncMock(side_effect=lambda repo, old, new: new == d))
    poller = analysis_triggers.AnalysisPoller()
    monkeypatch.setattr(poller, "_nightly_due", lambda _: True)
    assert await poller.poll_once() == []  # no stable release published yet
    releases.return_value = [github.StableRelease(2, "v2", datetime.now(timezone.utc))]

    if when == "release lookup":
        assert await poller.poll_once() == []
    else:
        (sid,) = await poller.poll_once()
        # Normal producers cannot overlap a manual analysis with the reserved release.
        with pytest.raises(ValueError, match="already in flight"):
            await start_manual()
        await finish(sid)
        await finish(await start_manual(), sha=d)

        runner = SessionManager()
        monkeypatch.setattr(runner, "request_scheduler_pass", lambda: None)
        monkeypatch.setattr(db, "add_event", AsyncMock())
        assert await runner.take_up_again(await db.get_session(sid)) is None
    assert await poller.poll_once() == []


async def test_paused_time_counts_only_recorded_intervals_and_closes_on_cancel(database):
    async with database.begin() as conn:
        sid = (await conn.execute(text("""
                INSERT INTO agent_sessions (workspace_id, task, status, started_at)
                VALUES (1, 'synthetic pause timing', 'running', '2026-11-01T08:00:00Z')
                RETURNING id
                """))).scalar_one()
        await conn.execute(
            text("""
                INSERT INTO agent_events (session_id, ts, kind, payload) VALUES
                (:id, '2026-11-01T08:01:00Z', 'log', '{}'),
                (:id, '2026-11-01T08:02:00Z', 'capacity', '{"decision":"pause"}'),
                (:id, '2026-11-01T09:02:00Z', 'capacity', '{"decision":"resume"}'),
                (:id, '2026-11-01T12:20:00Z', 'log', '{}'),
                (:id, '2026-11-01T12:21:00Z', 'capacity', '{"decision":"pause"}'),
                (:id, '2026-11-01T12:26:00Z', 'capacity', '{"decision":"resume"}')
                """),
            {"id": sid},
        )

    listed = (await db.list_sessions(limit=1))[0]
    assert listed["paused_seconds"] == 3900
    assert listed["paused_since"] is None

    assert await db.transition_session(sid, SessionStatus.PAUSED, capacity_reason="yield to user requests")
    detail = await db.get_session(sid, include_pauses=True)
    assert detail["paused_since"] is not None
    assert detail["paused_seconds"] == 3900
    events = await db.list_events(sid)
    assert events[-1]["payload"] == {"decision": "pause", "reason": "yield to user requests"}

    assert not await db.transition_session(sid, SessionStatus.PAUSED)
    assert await db.transition_session(sid, SessionStatus.RUNNING, capacity_reason="lane clear")
    resumed = (await db.list_sessions(limit=1))[0]
    assert resumed["paused_since"] is None
    assert resumed["paused_seconds"] >= 3900

    assert await db.transition_session(sid, SessionStatus.PAUSED)
    assert await db.transition_session(sid, SessionStatus.CANCELLED)
    ended = await db.get_session(sid, include_pauses=True)
    assert ended["paused_since"] is None
    assert ended["paused_seconds"] >= resumed["paused_seconds"]
    events = await db.list_events(sid)
    assert [e["payload"].get("decision") for e in events[-4:]] == ["pause", "resume", "pause", "pause_end"]


async def test_worker_claim_result_and_event_replay_are_atomic_and_ownership_survives_disconnect(database):
    migration = (
        Path(__file__).resolve().parents[2]
        / "logos-webservice/src/main/resources/liquibase/changelog/127_agent_worker_sessions.xml"
    )
    sql = ElementTree.parse(migration).find(".//{*}sql").text
    async with database.begin() as conn:
        await conn.execute(text("ALTER TABLE agent_sessions DROP COLUMN worker_id"))
        raw = await conn.get_raw_connection()
        await raw.driver_connection.execute(sql)
    sid = await _queued_job(database, automatic=True)
    worker = "runner-dev"

    def body(**fields):
        return {**fields, "_request_id": str(uuid.uuid4()), "_issued_at": int(time.time())}

    claim = body(session_id=sid, max_active=1, memory_mb=1024)
    with pytest.raises(HTTPException) as unavailable:
        await worker_store.store("claim_session", claim.copy(), worker)
    assert unavailable.value.status_code == 503
    assert (await db.get_session(sid))["status"] == "queued"

    async with database.begin() as conn:
        await conn.execute(
            text("""
            INSERT INTO agent_worker_registry (environment, worker_id, installation_id, last_contact, ready, resources)
            VALUES ('dev', :worker, :installation, now(), true, '{}')
        """),
            {"worker": worker, "installation": uuid.uuid4()},
        )
    first, replay = await asyncio.gather(*(worker_store.store("claim_session", claim.copy(), worker) for _ in range(2)))
    assert first == replay
    assert first["worker_id"] == worker
    assert first["status"] == "starting"
    assert await worker_store.store("claim_session", body(session_id=sid), worker) is None
    assert [row["id"] for row in await worker_store.store("sessions_in_status", {"status": "starting"}, worker)] == [
        sid
    ]
    assert await worker_store.store("sessions_in_status", {"status": "starting"}, "other") == []

    for op, patch in [
        ("get_session", {"session_id": sid}),
        ("transition_session", body(session_id=sid, target="running")),
        ("egress_grant", {"session_id": sid}),
        ("analysis_checkout_key", {"session_id": sid}),
        ("fleet_configuration_key", {"session_id": sid}),
    ]:
        with pytest.raises(HTTPException) as unassigned:
            await worker_store.store(op, patch, "other")
        assert unassigned.value.status_code == 404

    running = body(session_id=sid, target="running", started_at=datetime.now(timezone.utc).isoformat())
    assert await worker_store.store("transition_session", running.copy(), worker) is True
    assert await worker_store.store("transition_session", running.copy(), worker) is True
    terminal = body(session_id=sid, target="succeeded", exit_code=0, finished_at=datetime.now(timezone.utc).isoformat())
    assert await worker_store.store("transition_session", terminal.copy(), worker) is True
    assert await worker_store.store("transition_session", terminal.copy(), worker) is True
    event = body(session_id=sid, kind="status", payload={"status": "succeeded"})
    await asyncio.gather(*(worker_store.store("add_event", event.copy(), worker) for _ in range(2)))
    assignment, status = await db.list_events(sid)
    assert assignment["kind"] == "log"
    (line,) = assignment["payload"]["lines"]
    assert line.startswith(f"Assigned to worker {worker}. Last contact ") and line.endswith(" UTC.")
    assert status["kind"] == "status" and status["payload"]["status"] == "succeeded"
    with pytest.raises(HTTPException) as collision:
        await worker_store.store("add_event", {**event, "payload": {"status": "failed"}}, worker)
    assert collision.value.status_code == 409
    with pytest.raises(HTTPException) as forbidden_field:
        await worker_store.store(
            "transition_session", body(session_id=sid, target="running", worker_id="other"), worker
        )
    assert forbidden_field.value.status_code == 422
    with pytest.raises(HTTPException) as arbitrary:
        await worker_store.store("create_session", {}, worker)
    assert arbitrary.value.status_code == 404

    # A runner that crashes after enqueuing a CI repair loses its request ID.
    # Recovery of the old check watch still resolves to the same successor.
    successor, replay = await asyncio.gather(
        *(worker_store.store("retry_session", body(session_id=sid, note="repeat"), worker) for _ in range(2))
    )
    assert successor and successor == replay
    assert (await db.get_session(successor))["worker_id"] is None


async def test_archived_volume_cleanup_cannot_remove_a_revived_checkout(database):
    workspace = await db.create_workspace("ephemeral-volume", "main", "test", ephemeral=True)
    sid = await db.create_session(**_session(workspace_id=workspace["id"]))
    owner = db.worker_identity.set("dev-worker")
    try:
        # A queued or running session keeps this generation even after a sweep selected it.
        assert not await db.archive_workspace(workspace["id"], workspace["volume_name"])
        await db.update_session(sid, status="succeeded")
        assert await db.archive_workspace(workspace["id"], workspace["volume_name"])
        revived = await db.create_workspace("ephemeral-volume", "main", "test", ephemeral=True)
        assert revived["id"] == workspace["id"] and revived["volume_name"] != workspace["volume_name"]
        assert not await db.archive_workspace(revived["id"], workspace["volume_name"])
        async with database.begin() as conn:
            cleanup = (await conn.execute(text("SELECT * FROM agent_worker_cleanup"))).mappings().one()
            assert cleanup["volume_name"] == workspace["volume_name"]
            assert cleanup["cache_name"] == db.cache_volume_for(workspace)
            assert db.cache_volume_for(revived) != cleanup["cache_name"]
    finally:
        db.worker_identity.reset(owner)
