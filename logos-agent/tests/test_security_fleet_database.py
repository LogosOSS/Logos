"""PostgreSQL regression of the fleet security schema.

Run with SECURITY_TEST_DATABASE_URL=postgresql+asyncpg://... against a test DB.
"""

import os

import pytest
from app import db
from sqlalchemy import text
from sqlalchemy.exc import IntegrityError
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


# --- findings intake ---

from app import security_scans  # noqa: E402


def vuln(vid="CVE-2026-0001", severity="LOW", package="libc", installed="1.0", **extra):
    return {
        "VulnerabilityID": vid,
        "PkgName": package,
        "InstalledVersion": installed,
        "Severity": severity,
        **extra,
    }


def scan(vulns, at=T0, target="os", **extra):
    base = {
        "image_digest": IMG,
        "scanned_at": at,
        "report": {"Results": [{"Target": target, "Vulnerabilities": vulns}]},
    }
    return security_scans.ScanInput.model_validate({**base, **extra})


async def finding_rows(engine, kind="image", key=IMG):
    async with engine.connect() as conn:
        rows = await conn.execute(
            text("""SELECT advisory_id, package, severity, scanned_at FROM security_fleet_findings
                WHERE subject_kind = :k AND subject_key = :s ORDER BY advisory_id, package"""),
            {"k": kind, "s": key},
        )
        return list(rows)


async def count(engine, table):
    async with engine.connect() as conn:
        return (await conn.execute(text(f"SELECT count(*) FROM {table}"))).scalar_one()


async def test_fleet_image_scan_stores_all_severities_and_creates_no_incident(database):
    levels = ["UNKNOWN", "LOW", "MEDIUM", "HIGH", "CRITICAL"]
    body = scan([vuln(f"CVE-2026-{i:04d}", s) for i, s in enumerate(levels)])
    result = await security_scans.ingest_scan(body, "key:1")
    assert result["stored"] == 5 and result["unchanged"] is False and result["accepted"] == 0
    assert [r.severity for r in await finding_rows(database)] == levels
    assert await count(database, "security_incidents") == 0
    async with database.connect() as conn:
        image = (
            await conn.execute(text("SELECT scan, scanned_at, findings_scanned_at FROM security_fleet_images"))
        ).one()
    assert (image.scan, image.scanned_at, image.findings_scanned_at) == ("scanned", T0, T0)


async def test_legacy_repository_path_runs_in_addition_for_cve_ids_only(database):
    from app import security_store
    from app.security_models import RepositoryInput

    repo = await security_store.enroll(RepositoryInput(repo_slug="example/app", verification_command="make"), "admin")
    body = scan(
        [vuln("CVE-2026-0001", "CRITICAL"), vuln("DLA-1234-1", "CRITICAL", package="x")], repository_id=repo["id"]
    )
    result = await security_scans.ingest_scan(body, "admin")
    assert result["accepted"] == 1 and result["stored"] == 2
    assert await count(database, "security_incidents") == 1
    async with database.connect() as conn:
        linked = (await conn.execute(text("SELECT repository_id FROM security_fleet_images"))).scalar_one()
    assert linked == repo["id"]


async def test_unknown_repository_is_rejected_before_anything_is_stored(database):
    with pytest.raises(ValueError, match="Register the repository"):
        await security_scans.ingest_scan(scan([vuln()], repository_id=999), "admin")
    assert await count(database, "security_fleet_findings") == 0


async def test_host_scan_is_stored_under_the_host_key(database):
    body = security_scans.ScanInput.model_validate(
        {
            "host": "app01.example.org",
            "scanned_at": T0,
            "report": {"Results": [{"Target": "pkgs", "Vulnerabilities": [vuln()]}]},
        }
    )
    assert (await security_scans.ingest_scan(body, "key:1"))["stored"] == 1
    assert len(await finding_rows(database, "host", "app01.example.org")) == 1
    assert await count(database, "security_fleet_images") == 0


async def test_newer_scan_replaces_finding_set(database):
    await security_scans.ingest_scan(scan([vuln("CVE-2026-0001"), vuln("CVE-2026-0002")]), "t")
    later = T0 + timedelta(hours=1)
    result = await security_scans.ingest_scan(scan([vuln("CVE-2026-0002", "HIGH")], at=later), "t")
    assert result["stored"] == 1
    rows = await finding_rows(database)
    assert [(r.advisory_id, r.severity, r.scanned_at) for r in rows] == [("CVE-2026-0002", "HIGH", later)]


async def test_older_scan_is_409_equal_is_noop(database):
    await security_scans.ingest_scan(scan([vuln()]), "t")
    same = await security_scans.ingest_scan(scan([vuln("CVE-2026-0009")]), "t")
    assert same["unchanged"] is True and same["stored"] == 0
    assert [r.advisory_id for r in await finding_rows(database)] == ["CVE-2026-0001"]
    with pytest.raises(security_fleet.StaleSnapshot):
        await security_scans.ingest_scan(scan([vuln()], at=T0 - timedelta(minutes=1)), "t")


async def test_empty_host_report_is_recorded_and_guards_staleness(database):
    def host_scan(vulns, at):
        report = {"Results": [{"Target": "p", "Vulnerabilities": vulns}]}
        return security_scans.ScanInput.model_validate({"host": "h.example.org", "scanned_at": at, "report": report})

    later = T0 + timedelta(hours=1)
    await security_scans.ingest_scan(host_scan([vuln()], T0), "t")
    await security_scans.ingest_scan(host_scan([], later), "t")
    assert await finding_rows(database, "host", "h.example.org") == []
    with pytest.raises(security_fleet.StaleSnapshot):
        await security_scans.ingest_scan(host_scan([vuln()], T0 + timedelta(minutes=5)), "t")


async def test_distribution_advisory_ids_are_stored_not_incidents(database):
    result = await security_scans.ingest_scan(scan([vuln("DLA-1234-1", "CRITICAL")]), "t")
    assert result["stored"] == 1 and result["incident_ids"] == []
    assert await count(database, "security_incidents") == 0


async def test_duplicate_rows_in_one_request_are_merged_last_wins(database):
    body = scan([vuln(severity="LOW"), vuln(severity="HIGH", FixedVersion="2.0")])
    assert (await security_scans.ingest_scan(body, "t"))["stored"] == 1
    assert [r.severity for r in await finding_rows(database)] == ["HIGH"]


async def test_advisory_text_is_upserted_and_blank_text_keeps_the_old(database):
    await security_scans.ingest_scan(scan([vuln(Title="First", Description="Details")]), "t")
    later = T0 + timedelta(hours=1)
    await security_scans.ingest_scan(scan([vuln()], at=later), "t")
    async with database.connect() as conn:
        row = (await conn.execute(text("SELECT title, description FROM security_fleet_advisories"))).one()
    assert (row.title, row.description) == ("First", "Details")
    await security_scans.ingest_scan(scan([vuln(Title="Second")], at=later + timedelta(hours=1)), "t")
    async with database.connect() as conn:
        row = (await conn.execute(text("SELECT title, description FROM security_fleet_advisories"))).one()
    assert (row.title, row.description) == ("Second", "")


async def test_fleet_scan_over_100_criticals_is_stored_without_incidents(database):
    body = scan([vuln(f"CVE-2026-{i:04d}", "CRITICAL", package=f"p{i}") for i in range(101)])
    result = await security_scans.ingest_scan(body, "key:1")
    assert result["stored"] == 101 and result["accepted"] == 0
    assert await count(database, "security_incidents") == 0


async def test_stale_repository_scan_runs_legacy_path_and_keeps_fleet_rows(database):
    from app import security_store
    from app.security_models import RepositoryInput

    repo = await security_store.enroll(RepositoryInput(repo_slug="example/app", verification_command="make"), "admin")
    later = T0 + timedelta(hours=1)
    first = await security_scans.ingest_scan(
        scan([vuln("CVE-2026-0002", "CRITICAL")], at=later, repository_id=repo["id"]), "admin"
    )
    assert first["accepted"] == 1
    older = await security_scans.ingest_scan(
        scan([vuln("CVE-2026-0002", "CRITICAL", installed="0.9")], repository_id=repo["id"]), "admin"
    )
    assert older["unchanged"] is True and older["stored"] == 0
    assert [r.advisory_id for r in await finding_rows(database)] == ["CVE-2026-0002"]
    async with database.connect() as conn:
        seen = (await conn.execute(text("SELECT scanned_at FROM security_scan_observations"))).scalars().all()
    assert seen == [later]


async def test_scan_host_is_normalised_like_inventory_keys(database):
    body = security_scans.ScanInput.model_validate(
        {
            "host": " App01.Example.org ",
            "scanned_at": T0,
            "report": {"Results": [{"Target": "p", "Vulnerabilities": [vuln()]}]},
        }
    )
    await security_scans.ingest_scan(body, "t")
    assert len(await finding_rows(database, "host", "app01.example.org")) == 1
    with pytest.raises(ValueError):
        security_scans.ScanInput.model_validate({"host": "not a host", "scanned_at": T0, "report": {}})
