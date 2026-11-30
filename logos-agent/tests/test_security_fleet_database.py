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


# --- inventory intake ---

from datetime import datetime, timedelta, timezone  # noqa: E402

from app import security_fleet  # noqa: E402
from app.security_fleet_models import InventoryInput  # noqa: E402

T0 = datetime(2026, 11, 30, 10, 0, tzinfo=timezone.utc)
IMG = "sha256:" + "b" * 64


def snapshot(hosts, at=T0, complete=True, source="fleet-orchestrator", **extra):
    return InventoryInput(
        source=source,
        observed_at=at,
        complete=complete,
        hosts=hosts,
        **extra,
    )


def vm(key, **extra):
    return {"key": key, "kind": "vm", "display_name": key, **extra}


async def host_rows(engine):
    async with engine.connect() as conn:
        rows = await conn.execute(text("SELECT key, source, removed_at, updated_at FROM security_fleet_hosts"))
        return {r.key: r for r in rows}


async def test_complete_snapshot_removes_absent_hosts_of_its_source_only(database):
    await security_fleet.ingest_inventory(snapshot([vm("a.example.org"), vm("b.example.org")]), "t")
    await security_fleet.ingest_inventory(snapshot([vm("x.example.org")], source="other"), "t")
    result = await security_fleet.ingest_inventory(snapshot([vm("a.example.org")], at=T0 + timedelta(hours=1)), "t")
    assert result == {"added": 0, "updated": 0, "removed": 1, "unchanged": False}
    rows = await host_rows(database)
    assert rows["a.example.org"].removed_at is None
    assert rows["b.example.org"].removed_at is not None
    assert rows["x.example.org"].removed_at is None


async def test_partial_snapshot_removes_nothing(database):
    await security_fleet.ingest_inventory(snapshot([vm("a.example.org"), vm("b.example.org")]), "t")
    result = await security_fleet.ingest_inventory(
        snapshot([vm("a.example.org")], at=T0 + timedelta(hours=1), complete=False), "t"
    )
    assert result["removed"] == 0
    assert all(r.removed_at is None for r in (await host_rows(database)).values())


async def test_containers_of_carried_host_are_replaced(database):
    first = vm("a.example.org", containers=[{"name": "web", "image_id": IMG}, {"name": "db", "image_id": IMG}])
    await security_fleet.ingest_inventory(snapshot([first]), "t")
    second = vm("a.example.org", containers=[{"name": "web", "image_id": IMG, "compose_project": "p"}])
    result = await security_fleet.ingest_inventory(snapshot([second], at=T0 + timedelta(hours=1)), "t")
    assert result["updated"] == 1
    async with database.connect() as conn:
        rows = (await conn.execute(text("SELECT name, compose_project FROM security_fleet_containers"))).all()
    assert [tuple(r) for r in rows] == [("web", "p")]


async def test_older_snapshot_is_409_equal_is_noop(database):
    images = [{"image_id": IMG, "repositories": ["registry.example.org/web"], "scan": "scanned"}]
    first = await security_fleet.ingest_inventory(snapshot([vm("a.example.org")], images=images), "t")
    assert first == {"added": 1, "updated": 0, "removed": 0, "unchanged": False}
    before = await host_rows(database)
    again = await security_fleet.ingest_inventory(snapshot([vm("a.example.org"), vm("n.example.org")]), "t")
    assert again == {"added": 0, "updated": 0, "removed": 0, "unchanged": True}
    after = await host_rows(database)
    assert set(after) == {"a.example.org"} and after["a.example.org"].updated_at == before["a.example.org"].updated_at
    with pytest.raises(security_fleet.StaleSnapshot):
        await security_fleet.ingest_inventory(snapshot([vm("a.example.org")], at=T0 - timedelta(minutes=1)), "t")
    async with database.connect() as conn:
        assert (await conn.execute(text("SELECT scan FROM security_fleet_images"))).scalar_one() == "scanned"


async def test_removed_host_returns_when_seen_again(database):
    await security_fleet.ingest_inventory(snapshot([vm("a.example.org")]), "t")
    await security_fleet.ingest_inventory(snapshot([], at=T0 + timedelta(hours=1)), "t")
    assert (await host_rows(database))["a.example.org"].removed_at is not None
    result = await security_fleet.ingest_inventory(snapshot([vm("a.example.org")], at=T0 + timedelta(hours=2)), "t")
    assert result["updated"] == 1 and result["added"] == 0
    assert (await host_rows(database))["a.example.org"].removed_at is None


async def test_unchanged_host_with_mixed_container_names_is_not_updated(database):
    names = ["Web", "db", "web-nginx-1", "webapp"]
    host = vm("a.example.org", containers=[{"name": n, "image_id": IMG} for n in names])
    await security_fleet.ingest_inventory(snapshot([host]), "t")
    before = await host_rows(database)
    result = await security_fleet.ingest_inventory(snapshot([host], at=T0 + timedelta(hours=1)), "t")
    assert result["updated"] == 0
    assert (await host_rows(database))["a.example.org"].updated_at == before["a.example.org"].updated_at
