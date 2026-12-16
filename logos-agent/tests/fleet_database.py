"""PostgreSQL fixture body shared by the fleet security database tests.

Each test module wraps it in a fixture:

    @pytest.fixture
    async def database(monkeypatch, tmp_path):
        async for engine in fleet_database(monkeypatch, tmp_path):
            yield engine
"""

import os
import uuid
import xml.etree.ElementTree as ET
from pathlib import Path

from app import db
from sqlalchemy import text
from sqlalchemy.ext.asyncio import async_sessionmaker, create_async_engine

CHANGELOGS = Path(__file__).resolve().parents[2] / "logos-webservice/src/main/resources/liquibase/changelog"
CHANGELOG_FILES = (
    "080_security_incidents.xml",
    "081_security_manual_updates.xml",
    "094_security_feed_retry_window.xml",
    "112_fleet_security.xml",
    "129_fleet_container_exposure.xml",
    "130_fleet_notes.xml",
)


async def fleet_database(monkeypatch, tmp_path):
    """Yield an engine on a private schema holding the security tables and stubs of foreign tables."""
    url = os.environ["SECURITY_TEST_DATABASE_URL"]
    schema = "fleet_test_" + uuid.uuid4().hex
    admin = create_async_engine(url)
    async with admin.begin() as conn:
        await conn.execute(text(f"CREATE SCHEMA {schema}"))
    engine = create_async_engine(url, connect_args={"server_settings": {"search_path": schema}})
    factory = async_sessionmaker(engine)
    monkeypatch.setattr(db, "sessionmaker", lambda: factory)
    try:
        async with engine.begin() as conn:
            await conn.execute(text("""CREATE TABLE agent_workspaces (
                id SERIAL PRIMARY KEY, name text UNIQUE, base_branch text, volume_name text,
                created_by text, ephemeral boolean)"""))
            await conn.execute(text("""CREATE TABLE agent_sessions (
                worker_id TEXT, model text, branch_name text, memory_override_mb integer,
                inference_provider_id integer, inference_model_id integer, created_at timestamptz DEFAULT now(),
                id SERIAL PRIMARY KEY, workspace_id integer REFERENCES agent_workspaces(id),
                task text, status text, created_by text, open_pull_request boolean,
                deploy_to_dev boolean, screenshot_paths jsonb, no_push boolean, trigger_kind text,
                trigger_ref text, priority integer, priority_reason text, repo_url text, repo_slug text,
                error text, pr_url text, verification_command text, team_repository_id integer)"""))
            await conn.execute(text("""CREATE TABLE team_repositories (
                id SERIAL PRIMARY KEY, team_id integer, repo_url text, repo_slug text, branch text DEFAULT 'main',
                agent_enabled boolean DEFAULT false, automatic_workflow_analysis boolean DEFAULT false)"""))
            await conn.execute(text("""CREATE TABLE team_repository_credentials (
                id SERIAL PRIMARY KEY, team_repository_id integer, encrypted_private_key text,
                revoked_at timestamptz)"""))
            await conn.execute(text("""CREATE TABLE api_keys (
                id SERIAL PRIMARY KEY, key_value TEXT UNIQUE, team_id INT, is_active BOOL)"""))
            for name in CHANGELOG_FILES:
                sql = (
                    ET.parse(CHANGELOGS / name)
                    .getroot()
                    .find(".//{http://www.liquibase.org/xml/ns/dbchangelog}sql")
                    .text
                )
                for statement in sql.split(";"):
                    if statement.strip():
                        await conn.execute(text(statement))
        yield engine
    finally:
        await engine.dispose()
        async with admin.begin() as conn:
            await conn.execute(text(f"DROP SCHEMA {schema} CASCADE"))
        await admin.dispose()
