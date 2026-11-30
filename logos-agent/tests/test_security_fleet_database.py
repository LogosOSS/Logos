"""PostgreSQL regression of the fleet security schema.

Run with SECURITY_TEST_DATABASE_URL=postgresql+asyncpg://... against a test DB.
"""

import os

import pytest
from sqlalchemy import text
from sqlalchemy.exc import IntegrityError

from app import db
from tests.fleet_database import fleet_database

pytestmark = pytest.mark.skipif(
    not os.getenv("SECURITY_TEST_DATABASE_URL"), reason="PostgreSQL integration URL not set"
)


@pytest.fixture
async def database(monkeypatch, tmp_path):
    async for engine in fleet_database(monkeypatch, tmp_path):
        yield engine


async def insert_host(conn, key="host-a", kind="vm", coverage="ok"):
    await conn.execute(text("INSERT INTO security_fleet_sources (source) VALUES ('example') ON CONFLICT DO NOTHING"))
    await conn.execute(
        text("""INSERT INTO security_fleet_hosts (key, source, kind, display_name, coverage)
                VALUES (:key, 'example', :kind, 'Host A', :coverage)"""),
        {"key": key, "kind": kind, "coverage": coverage},
    )


async def rejected(engine, statement, **params):
    with pytest.raises(IntegrityError):
        async with engine.begin() as conn:
            await insert_host(conn, key="seed")
            await conn.execute(text(statement), params)


async def test_fleet_schema_applies_and_enforces_enums(database):
    async with database.begin() as conn:
        await insert_host(conn)
        await conn.execute(text("""INSERT INTO security_fleet_containers (host_key, name, image_id)
                    VALUES ('host-a', 'web', 'sha256:abc')"""))

    await rejected(
        database,
        "INSERT INTO security_fleet_hosts (key, source, kind, display_name, coverage)"
        " VALUES ('h2', 'example', 'container', 'H2', 'ok')",
    )
    await rejected(
        database,
        "INSERT INTO security_fleet_hosts (key, source, kind, display_name, coverage)"
        " VALUES ('h3', 'example', 'vm', 'H3', 'unknown')",
    )
    await rejected(
        database,
        "INSERT INTO security_fleet_images (image_id, scan) VALUES ('sha256:x', 'maybe')",
    )
    await rejected(
        database,
        """INSERT INTO security_fleet_findings (subject_kind, subject_key, advisory_id, package,
               installed_version, severity, target)
           VALUES ('pod', 'k', 'CVE-1', 'p', '1', 'HIGH', 't')""",
    )
    await rejected(
        database,
        """INSERT INTO security_fleet_findings (subject_kind, subject_key, advisory_id, package,
               installed_version, severity, target)
           VALUES ('image', 'k', 'CVE-1', 'p', '1', 'SEVERE', 't')""",
    )
    await rejected(
        database,
        """INSERT INTO security_fleet_assessments (advisory_id, package, installed_version, rating)
           VALUES ('CVE-1', 'p', '1', 'bad')""",
    )
    await rejected(
        database,
        """INSERT INTO security_fleet_assessments (advisory_id, package, installed_version, status)
           VALUES ('CVE-1', 'p', '1', 'done')""",
    )

    async with database.begin() as conn:
        await conn.execute(text("DELETE FROM security_fleet_hosts WHERE key = 'host-a'"))
        remaining = await conn.scalar(text("SELECT count(*) FROM security_fleet_containers"))
    assert remaining == 0


async def test_key_lookup_enforces_team_and_active(database):
    team, other = 3, 9
    keys = {
        "k-ingest": (team, True),
        "k-other": (other, True),
        "k-inactive": (team, False),
        "k-teamless": (None, True),
    }
    ids = {}
    async with database.begin() as conn:
        for value, (team_id, active) in keys.items():
            ids[value] = (
                await conn.execute(
                    text("INSERT INTO api_keys (key_value, team_id, is_active) VALUES (:v, :t, :a) RETURNING id"),
                    {"v": value, "t": team_id, "a": active},
                )
            ).scalar_one()

    assert await db.ingest_key_id("k-ingest", team) == ids["k-ingest"]
    assert await db.ingest_key_id("k-other", team) is None
    assert await db.ingest_key_id("k-inactive", team) is None
    assert await db.ingest_key_id("k-teamless", team) is None
    assert await db.ingest_key_id("unknown", team) is None

    assert await db.active_key_team("k-ingest") == team
    assert await db.active_key_team("k-other") == other
    assert await db.active_key_team("k-inactive") is None
    assert await db.active_key_team("k-teamless") is None
    assert await db.active_key_team("unknown") is None
