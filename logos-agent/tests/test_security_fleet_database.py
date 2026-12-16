"""PostgreSQL regression of the fleet security schema.

Run with SECURITY_TEST_DATABASE_URL=postgresql+asyncpg://... against a test DB.
"""

import asyncio
import json
import os
from unittest.mock import AsyncMock

import pytest
from app import controls, db, worker_control
from app.db import next_queued_session
from sqlalchemy import text
from sqlalchemy.exc import IntegrityError
from tests.fleet_database import fleet_database

pytestmark = pytest.mark.skipif(
    not os.getenv("SECURITY_TEST_DATABASE_URL"), reason="PostgreSQL integration URL not set"
)


@pytest.fixture
async def database(monkeypatch, tmp_path):
    # The fleet schema omits the dedicated worker registry and the operator controls.
    resources = worker_control.Resources(session_memory_mb=2048, budget_mb=24576)
    worker = worker_control.Status("worker", datetime.now(timezone.utc), True, resources)
    monkeypatch.setattr(worker_control, "status", AsyncMock(return_value=worker))
    monkeypatch.setattr(controls, "current", AsyncMock(return_value=controls.DEFAULT))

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
        assert await conn.scalar(text("SELECT groups FROM security_fleet_hosts WHERE key = 'host-a'")) == {}
        indexes = await conn.execute(
            text("SELECT indexname, indexdef FROM pg_indexes WHERE schemaname = current_schema()")
        )
        definitions = {name: definition for name, definition in indexes}
    assert "(assessment_id, id)" in definitions["idx_security_fleet_assessment_events_assessment"]
    assert "(session_id)" in definitions["idx_security_fleet_assessments_session"]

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


# --- pairs, fingerprints, classification, summary, retention ---

import httpx  # noqa: E402
from app import auth, main, security_fleet_views  # noqa: E402

IMG2 = "sha256:" + "c" * 64
IMG3 = "sha256:" + "d" * 64
IMG4 = "sha256:" + "e" * 64
IMG5 = "sha256:" + "f" * 64


def running(*images):
    return [
        {"name": f"c{i}", "image_id": image, "image_ref": f"registry.example.org/app{i}:1"}
        for i, image in enumerate(images)
    ]


def ok(key, *images, **extra):
    return vm(key, coverage="ok", containers=running(*images), **extra)


def scanned(*images):
    return [{"image_id": image, "scan": "scanned"} for image in images]


async def report(image, *vulns, at=T0, kind="image"):
    await security_fleet.store_findings(kind, image, at, [{"Target": "os", "Vulnerabilities": list(vulns)}], "t")


async def known_exploited(conn_engine, advisory_id):
    async with conn_engine.begin() as conn:
        await conn.execute(
            text("""INSERT INTO security_incidents (advisory_id, title, severity, known_exploited, source_url,
                        summary, importance, created_by)
                    VALUES (:id, 'KEV', 'high', true, 'https://example.org/kev', 's', 'i', 'feed')"""),
            {"id": advisory_id},
        )


async def assessments(engine):
    async with engine.connect() as conn:
        rows = await conn.execute(text("SELECT * FROM security_fleet_assessments ORDER BY advisory_id"))
        return {r.advisory_id: r for r in rows}


async def rate(engine, advisory_id, rating, override=None, status="rated"):
    async with engine.begin() as conn:
        await conn.execute(
            text("""UPDATE security_fleet_assessments SET rating = :rating, status = :status,
                        rated_fingerprint = evidence_fingerprint, override = CAST(:override AS jsonb),
                        report = CAST(:report AS jsonb)
                    WHERE advisory_id = :id"""),
            {
                "id": advisory_id,
                "rating": rating,
                "status": status,
                "override": json.dumps(override) if override else None,
                "report": json.dumps(
                    {"rationale": "r" * 40, "recommended_action": "a" * 20, "questions": [], "affected_hosts": []}
                ),
            },
        )


async def test_only_assessed_severities_and_kev_get_pairs(database):
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    await report(
        IMG,
        vuln("CVE-2026-0001", "MEDIUM"),
        vuln("CVE-2026-0002", "MEDIUM"),
        vuln("CVE-2026-0003", "HIGH"),
        vuln("CVE-2026-0004", "CRITICAL"),
        vuln("CVE-2026-0005", "LOW"),
    )
    await known_exploited(database, "CVE-2026-0001")
    assert await security_fleet.sync_assessments() == 3
    rows = await assessments(database)
    assert set(rows) == {"CVE-2026-0001", "CVE-2026-0003", "CVE-2026-0004"}
    assert all(r.status == "queued" and len(r.evidence_fingerprint) == 64 for r in rows.values())
    assert await security_fleet.sync_assessments() == 0


async def test_findings_of_removed_hosts_are_not_present(database):
    hosts = [ok("a.example.org", IMG), ok("b.example.org", IMG, IMG2, packages={"openssl": "3.0.0"})]
    await security_fleet.ingest_inventory(snapshot(hosts, images=scanned(IMG, IMG2)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL"))
    await report(IMG2, vuln("CVE-2026-0002", "CRITICAL"))
    await report("b.example.org", vuln("CVE-2026-0003", "CRITICAL", package="openssl", installed="3.0.0"), kind="host")
    await security_fleet.ingest_inventory(snapshot([hosts[0]], at=T0 + timedelta(hours=1)), "t")

    assert await security_fleet.sync_assessments() == 1
    assert set(await assessments(database)) == {"CVE-2026-0001"}
    evidence = await pair_evidence("CVE-2026-0001", "libc", "1.0")
    assert [h["key"] for h in evidence["subjects"][0]["hosts"]] == ["a.example.org"]

    view = await security_fleet_views.overview()
    assert [h["key"] for h in view["hosts"]] == ["a.example.org"]
    assert [h["key"] for h in view["removed"]] == ["b.example.org"]
    summary = await security_fleet_views.summary()
    assert [a["advisory_id"] for a in summary["armed"]] == ["CVE-2026-0001"]
    assert summary["hosts"]["total"] == 1


async def pair_evidence(advisory_id, package, installed_version):
    from app import db

    async with db.sessionmaker()() as conn:
        return await security_fleet.pair_evidence(conn, advisory_id, package, installed_version)


async def test_host_with_unscanned_image_is_unknown_not_clean(database):
    hosts = [
        ok("clean.example.org", IMG),
        ok("gap.example.org", IMG2),
        ok("unlisted.example.org", IMG3),
        ok("unreported.example.org", IMG4),
        ok("packages.example.org", packages={"openssl": "3.0.0"}),
        ok("packages-scanned.example.org", packages={"openssl": "3.0.0"}),
        ok("critical.example.org", IMG2, IMG5),
        vm("stale.example.org", coverage="stale", containers=running(IMG)),
    ]
    images = scanned(IMG, IMG4, IMG5) + [{"image_id": IMG2, "scan": "gap", "gap_reason": "registry unreachable"}]
    await security_fleet.ingest_inventory(snapshot(hosts, images=images), "t")
    await report(IMG)
    await report(IMG5, vuln("CVE-2026-0001", "CRITICAL"))
    await report("packages-scanned.example.org", kind="host")
    await security_fleet.sync_assessments()

    view = await security_fleet_views.overview()
    classes = {h["key"]: h["class"] for h in view["hosts"]}
    assert classes == {
        "clean.example.org": "clean",
        "gap.example.org": "unknown",
        "unlisted.example.org": "unknown",
        "unreported.example.org": "unknown",
        "packages.example.org": "unknown",
        "packages-scanned.example.org": "clean",
        "critical.example.org": "critical",
        "stale.example.org": "unknown",
    }
    assert view["counts"] == {"critical": 1, "relevant": 0, "clean": 2, "unknown": 5, "pending": 1}
    gaps = {g["image_id"]: (g["status"], g["hosts"]) for g in view["gaps"]}
    assert gaps == {
        IMG2: ("gap", ["critical.example.org", "gap.example.org"]),
        IMG3: ("gap", ["unlisted.example.org"]),
        IMG4: ("not_reported", ["unreported.example.org"]),
    }
    detail = await security_fleet_views.host_detail("gap.example.org")
    assert detail["host"]["class"] == "unknown" and detail["host"]["fully_scanned"] is False
    assert detail["containers"][0]["image_status"] == "gap"


async def test_coverage_flap_keeps_fingerprint_and_override(database):
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL", Title="Overflow"))
    await security_fleet.sync_assessments()
    override = {"rating": "low", "reason": "Mitigated by the edge proxy configuration.", "by": "admin"}
    await rate(database, "CVE-2026-0001", "urgent", override)
    before = (await assessments(database))["CVE-2026-0001"]

    later = T0 + timedelta(hours=1)
    flapped = vm("a.example.org", coverage="stale", coverage_reason="agent offline", containers=running(IMG))
    await security_fleet.ingest_inventory(
        snapshot([flapped], at=later, images=[{"image_id": IMG, "scan": "scanned", "scanned_at": later}]), "t"
    )
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL", Title="Overflow"), at=later)
    assert await security_fleet.sync_assessments() == 0

    after = (await assessments(database))["CVE-2026-0001"]
    assert after.evidence_fingerprint == before.evidence_fingerprint == after.rated_fingerprint
    assert (after.status, after.rating, after.override) == ("rated", "urgent", override)
    assert await count(database, "security_fleet_assessment_events") == 0
    detail = await security_fleet_views.host_detail("a.example.org")
    assert detail["findings"][0]["effective_rating"] == "low" and detail["findings"][0]["rated"] is True


async def test_new_host_running_image_requeues_pair_and_clears_override(database):
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL"))
    await security_fleet.sync_assessments()
    override = {"rating": "low", "reason": "Mitigated by the edge proxy configuration.", "by": "admin"}
    await rate(database, "CVE-2026-0001", "urgent", override)
    before = (await assessments(database))["CVE-2026-0001"]

    hosts = [ok("a.example.org", IMG), ok("b.example.org", IMG)]
    await security_fleet.ingest_inventory(snapshot(hosts, at=T0 + timedelta(hours=1)), "t")
    assert await security_fleet.sync_assessments() == 1

    after = (await assessments(database))["CVE-2026-0001"]
    assert after.evidence_fingerprint != before.evidence_fingerprint
    assert (after.status, after.override, after.rating) == ("queued", None, "urgent")
    async with database.connect() as conn:
        events = (await conn.execute(text("SELECT * FROM security_fleet_assessment_events"))).all()
    assert [(e.assessment_id, e.status, e.created_by) for e in events] == [
        (after.id, "override_cleared", "LogosOSSAgent")
    ]
    assert events[0].detail["override"] == override


async def test_analyzing_pair_gets_the_new_fingerprint_and_loses_its_override(database):
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL"))
    await security_fleet.sync_assessments()
    override = {"rating": "low", "reason": "Mitigated by the edge proxy configuration.", "by": "admin"}
    await rate(database, "CVE-2026-0001", None, override, status="analyzing")
    before = (await assessments(database))["CVE-2026-0001"]

    hosts = [ok("a.example.org", IMG), ok("b.example.org", IMG)]
    await security_fleet.ingest_inventory(snapshot(hosts, at=T0 + timedelta(hours=1)), "t")
    assert await security_fleet.sync_assessments() == 0
    after = (await assessments(database))["CVE-2026-0001"]
    assert after.evidence_fingerprint != before.evidence_fingerprint
    assert after.rated_fingerprint == before.evidence_fingerprint
    assert (after.status, after.override) == ("analyzing", None)
    async with database.connect() as conn:
        events = (await conn.execute(text("SELECT * FROM security_fleet_assessment_events"))).all()
    assert [(e.status, e.created_by, e.detail["override"]) for e in events] == [
        ("override_cleared", "LogosOSSAgent", override)
    ]


async def test_pending_age_survives_requeue(database):
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    await report(IMG, vuln("CVE-2026-0001", "HIGH"))
    await security_fleet.sync_assessments()
    before = await security_fleet_views.summary()
    assert before["pending"] == 1 and before["oldest_pending_since"] is not None

    hosts = [ok("a.example.org", IMG), ok("b.example.org", IMG)]
    await security_fleet.ingest_inventory(snapshot(hosts, at=T0 + timedelta(hours=1)), "t")
    assert await security_fleet.sync_assessments() == 1
    row = (await assessments(database))["CVE-2026-0001"]
    assert row.updated_at > row.created_at
    after = await security_fleet_views.summary()
    assert after["pending"] == 1 and after["oldest_pending_since"] == before["oldest_pending_since"]


async def test_summary_counts_and_rated_flag(database):
    hosts = [
        ok("a.example.org", IMG),
        ok("b.example.org", IMG2),
        ok("c.example.org", IMG3),
        ok("d.example.org", IMG4),
        vm("e.example.org", coverage="stale", containers=running(IMG5)),
    ]
    await security_fleet.ingest_inventory(snapshot(hosts, images=scanned(IMG, IMG2, IMG3, IMG4, IMG5)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL"))
    await report(IMG2, vuln("CVE-2026-0002", "HIGH"))
    await report(IMG3, vuln("CVE-2026-0003", "HIGH"), vuln("CVE-2026-0009", "MEDIUM"))
    await report(IMG4, vuln("CVE-2026-0004", "HIGH"))
    await report(IMG5, vuln("CVE-2026-0005", "HIGH"))
    await security_fleet.sync_assessments()

    summary = await security_fleet_views.summary()
    assert summary["armed"] == [
        {
            "advisory_id": "CVE-2026-0001",
            "package": "libc",
            "installed_version": "1.0",
            "rating": "unconfirmed",
            "rated": False,
            "since": summary["armed"][0]["since"],
        }
    ]
    assert summary["armed"][0]["since"] is not None

    await rate(database, "CVE-2026-0002", "urgent")
    await rate(database, "CVE-2026-0004", "relevant")
    await rate(database, "CVE-2026-0005", None, status="failed")
    summary = await security_fleet_views.summary()
    assert summary["hosts"] == {"total": 5, "critical": 2, "relevant": 1, "clean": 1, "unknown": 1}
    assert summary["ratings"] == {"urgent": 1, "unconfirmed": 1, "relevant": 1, "low": 0, "not_relevant": 0}
    assert summary["pending"] == 3 and summary["failed"] == 1
    assert summary["oldest_pending_since"] is not None
    assert [(a["advisory_id"], a["rating"], a["rated"]) for a in summary["armed"]] == [
        ("CVE-2026-0002", "urgent", True),
        ("CVE-2026-0001", "unconfirmed", False),
    ]
    assert (summary["armed_total"], summary["armed_truncated"]) == (2, False)
    assert isinstance(summary["generated_at"], datetime)

    detail = await security_fleet_views.host_detail("c.example.org")
    findings = {f["advisory_id"]: f for f in detail["findings"]}
    assert findings["CVE-2026-0003"]["effective_rating"] is None and findings["CVE-2026-0003"]["pending"] is True
    assert findings["CVE-2026-0009"]["assessment_id"] is None and findings["CVE-2026-0009"]["pending"] is False
    assert findings["CVE-2026-0009"]["severity"] == "MEDIUM"


async def test_rating_of_superseded_evidence_is_not_effective(database):
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL"), vuln("CVE-2026-0002", "HIGH"))
    await security_fleet.sync_assessments()
    await rate(database, "CVE-2026-0001", "not_relevant")
    await rate(database, "CVE-2026-0002", "low")
    summary = await security_fleet_views.summary()
    assert summary["hosts"]["clean"] == 1 and summary["armed"] == []

    later = snapshot([ok("a.example.org", IMG), ok("b.example.org", IMG)], at=T0 + timedelta(hours=1))
    await security_fleet.ingest_inventory(later, "t")
    await security_fleet.sync_assessments()

    summary = await security_fleet_views.summary()
    assert summary["hosts"]["critical"] == 2 and summary["hosts"]["clean"] == 0
    assert [(a["advisory_id"], a["rating"], a["rated"]) for a in summary["armed"]] == [
        ("CVE-2026-0001", "unconfirmed", False)
    ]
    assert summary["pending"] == 2
    findings = {f["advisory_id"]: f for f in (await security_fleet_views.host_detail("b.example.org"))["findings"]}
    assert findings["CVE-2026-0001"]["effective_rating"] == "unconfirmed"
    assert findings["CVE-2026-0002"]["effective_rating"] is None and findings["CVE-2026-0002"]["pending"] is True

    override = {"rating": "not_relevant", "reason": "r" * 20, "by": "admin", "at": T0.isoformat()}
    async with database.begin() as conn:
        await conn.execute(
            text("UPDATE security_fleet_assessments SET override = CAST(:o AS jsonb) WHERE advisory_id = :id"),
            {"o": json.dumps(override), "id": "CVE-2026-0001"},
        )
    summary = await security_fleet_views.summary()
    assert summary["armed"] == [] and summary["hosts"]["clean"] == 2


async def test_armed_truncation_keeps_rated_urgent_pairs(database):
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    defaults = [vuln(f"CVE-2026-{n:05d}", "CRITICAL") for n in range(1002)]
    rated = [vuln(f"CVE-2099-000{n}", "CRITICAL") for n in (1, 2, 3)]
    await report(IMG, *defaults, *rated)
    await security_fleet.sync_assessments()
    await rate(database, "CVE-2099-0003", "unconfirmed")
    await rate(database, "CVE-2099-0002", "urgent")
    await rate(database, "CVE-2099-0001", "urgent")

    summary = await security_fleet_views.summary()
    assert (summary["armed_total"], summary["armed_truncated"]) == (1005, True)
    assert len(summary["armed"]) == security_fleet_views.ARMED_LIMIT
    assert [(a["advisory_id"], a["rating"], a["rated"]) for a in summary["armed"][:4]] == [
        ("CVE-2099-0001", "urgent", True),
        ("CVE-2099-0002", "urgent", True),
        ("CVE-2099-0003", "unconfirmed", True),
        ("CVE-2026-00000", "unconfirmed", False),
    ]
    assert summary["armed"][-1]["advisory_id"] == "CVE-2026-00996"


async def test_critical_is_tracked_when_the_setting_names_only_high(database, monkeypatch):
    monkeypatch.setattr(security_fleet, "settings", replace(security_fleet.settings, fleet_assess_severities=("HIGH",)))
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL"), vuln("CVE-2026-0002", "HIGH"), vuln("CVE-2026-0003", "MEDIUM"))
    assert await security_fleet.sync_assessments() == 2
    assert set(await assessments(database)) == {"CVE-2026-0001", "CVE-2026-0002"}

    summary = await security_fleet_views.summary()
    assert [(a["advisory_id"], a["rating"], a["rated"]) for a in summary["armed"]] == [
        ("CVE-2026-0001", "unconfirmed", False)
    ]
    assert summary["hosts"]["critical"] == 1 and summary["pending"] == 2


async def test_overview_sort_is_deterministic(database):
    hosts = [
        ok("z-clean.example.org", IMG5),
        ok("m-crit.example.org", IMG),
        vm("b-unknown.example.org", coverage="failed"),
        ok("y-crit.example.org", IMG, IMG2),
        ok("a-crit.example.org", IMG),
        ok("c-relevant.example.org", IMG3),
        ok("a-clean.example.org"),
    ]
    await security_fleet.ingest_inventory(snapshot(hosts, images=scanned(IMG, IMG2, IMG3, IMG5)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL"))
    await report(IMG2, vuln("CVE-2026-0002", "CRITICAL"))
    await report(IMG3, vuln("CVE-2026-0003", "HIGH"))
    await report(IMG5)
    await security_fleet.sync_assessments()
    await rate(database, "CVE-2026-0003", "relevant")

    view = await security_fleet_views.overview()
    order = [h["key"] for h in view["hosts"]]
    assert order == [
        "y-crit.example.org",
        "a-crit.example.org",
        "m-crit.example.org",
        "c-relevant.example.org",
        "a-clean.example.org",
        "z-clean.example.org",
        "b-unknown.example.org",
    ]
    assert view["hosts"][0]["counts"]["unconfirmed"] == 2
    assert (await security_fleet_views.overview())["hosts"] == view["hosts"]


async def test_cleanup_keeps_a_host_that_inventory_restores_meanwhile(database):
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    async with database.begin() as conn:
        await conn.execute(text("UPDATE security_fleet_hosts SET removed_at = :at"), {"at": T0 - timedelta(days=40)})

    restore = await database.connect()
    transaction = await restore.begin()
    await restore.execute(text("UPDATE security_fleet_hosts SET removed_at = NULL WHERE key = 'a.example.org'"))
    cleanup = asyncio.create_task(security_fleet.cleanup(T0))
    await asyncio.sleep(0.5)
    assert not cleanup.done()
    await transaction.commit()
    await restore.close()

    result = await cleanup
    assert result["hosts"] == 0
    assert list(await host_rows(database)) == ["a.example.org"]
    assert await count(database, "security_fleet_containers") == 1


async def test_inventory_restores_containers_of_a_host_that_cleanup_deletes_meanwhile(database):
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    async with database.begin() as conn:
        await conn.execute(text("UPDATE security_fleet_hosts SET removed_at = :at"), {"at": T0 - timedelta(days=40)})

    cleanup = await database.connect()
    transaction = await cleanup.begin()
    await cleanup.execute(text("SELECT key FROM security_fleet_hosts WHERE key = 'a.example.org' FOR UPDATE"))
    later = snapshot([ok("a.example.org", IMG)], images=scanned(IMG), at=T0 + timedelta(hours=1))
    inventory = asyncio.create_task(security_fleet.ingest_inventory(later, "t"))
    await asyncio.sleep(0.5)
    assert not inventory.done()
    await cleanup.execute(text("DELETE FROM security_fleet_hosts WHERE key = 'a.example.org'"))
    await transaction.commit()
    await cleanup.close()

    result = await inventory
    assert result["added"] == 1
    assert list(await host_rows(database)) == ["a.example.org"]
    assert await count(database, "security_fleet_containers") == 1


async def test_cleanup_respects_30_and_90_days(database):
    hosts = [
        ok("gone.example.org", IMG, packages={"openssl": "3.0.0"}),
        ok("live.example.org", IMG2, IMG3, IMG4),
    ]
    await security_fleet.ingest_inventory(snapshot(hosts, images=scanned(IMG, IMG2, IMG3)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL"))
    await report(IMG2, vuln("CVE-2026-0002", "CRITICAL"))
    await report(IMG3, vuln("CVE-2026-0003", "LOW"))
    await report(IMG4, vuln("CVE-2026-0005", "LOW"))
    await report("gone.example.org", vuln("CVE-2026-0004", "LOW"), kind="host")
    await security_fleet.sync_assessments()
    # The live host stops running IMG3 and IMG4, and the other host disappears.
    later = T0 + timedelta(hours=1)
    await security_fleet.ingest_inventory(snapshot([ok("live.example.org", IMG2)], at=later), "t")
    async with database.begin() as conn:
        await conn.execute(
            text("UPDATE security_fleet_hosts SET removed_at = :at WHERE removed_at IS NOT NULL"), {"at": T0}
        )
        used = dict((await conn.execute(text("SELECT image_id, last_used_at FROM security_fleet_images"))).all())
        # IMG4 was last used on day 20; a fresh report of IMG3 does not count as use.
        await conn.execute(
            text("UPDATE security_fleet_images SET last_used_at = :at WHERE image_id = :id"),
            {"at": T0 + timedelta(days=20), "id": IMG4},
        )
    assert used == {IMG: T0, IMG2: later, IMG3: T0, IMG4: T0}
    await report(IMG3, vuln("CVE-2026-0003", "LOW"), at=T0 + timedelta(days=25))

    nothing = {"hosts": 0, "host_findings": 0, "images": 0, "image_findings": 0, "assessments": 0}
    assert await security_fleet.cleanup(T0 + timedelta(days=29)) == nothing
    assert await count(database, "security_fleet_findings") == 5

    removed = await security_fleet.cleanup(T0 + timedelta(days=31))
    assert removed == {"hosts": 1, "host_findings": 1, "images": 2, "image_findings": 2, "assessments": 0}
    assert set(await host_rows(database)) == {"live.example.org"}
    assert [r.advisory_id for r in await finding_rows(database, key=IMG2)] == ["CVE-2026-0002"]
    assert [r.advisory_id for r in await finding_rows(database, key=IMG4)] == ["CVE-2026-0005"]
    assert await finding_rows(database, key=IMG3) == []
    async with database.connect() as conn:
        kept = set((await conn.execute(text("SELECT image_id FROM security_fleet_images"))).scalars())
    assert kept == {IMG2, IMG4}
    assert set(await assessments(database)) == {"CVE-2026-0001", "CVE-2026-0002"}

    assert await security_fleet.cleanup(T0 + timedelta(days=29 + 89)) == nothing | {"images": 1, "image_findings": 1}
    assert (await security_fleet.cleanup(T0 + timedelta(days=29 + 91)))["assessments"] == 1
    assert set(await assessments(database)) == {"CVE-2026-0002"}


async def test_returning_pair_restarts_the_90_day_clock(database):
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL"))
    await security_fleet.sync_assessments()
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org")], at=T0 + timedelta(hours=1)), "t")
    await security_fleet.cleanup(T0)
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], at=T0 + timedelta(hours=2)), "t")
    await security_fleet.cleanup(T0 + timedelta(days=10))
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org")], at=T0 + timedelta(hours=3)), "t")
    await security_fleet.cleanup(T0 + timedelta(days=20))
    # Absent since day 20, not day 0: kept at day 100, deleted after day 110.
    assert (await security_fleet.cleanup(T0 + timedelta(days=100)))["assessments"] == 0
    assert (await security_fleet.cleanup(T0 + timedelta(days=111)))["assessments"] == 1


async def test_fleet_routes(database):
    admin = auth.Principal("admin-subject", "admin", frozenset({"logos_admin"}))
    main.app.dependency_overrides[auth.current_principal] = lambda: admin
    main.app.dependency_overrides[auth.require_security_ingest] = lambda: admin
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL", Title="Overflow"))
    await security_fleet.sync_assessments()
    try:
        async with httpx.AsyncClient(transport=httpx.ASGITransport(app=main.app), base_url="http://test") as client:
            view = (await client.get("/security/fleet")).json()
            assert view["counts"]["critical"] == 1
            detail = (await client.get("/security/fleet/hosts/a.example.org")).json()
            assert detail["findings"][0]["title"] == "Overflow"
            assert detail["host"]["observed_at"].startswith("2026-11-30T10:00:00")
            assert (await client.get("/security/fleet/hosts/missing.example.org")).status_code == 404
            summary = (await client.get("/security/fleet/summary")).json()
            assert summary["armed"][0]["advisory_id"] == "CVE-2026-0001"
    finally:
        main.app.dependency_overrides.clear()


from dataclasses import replace  # noqa: E402

from app import security_fleet_assess, security_fleet_models  # noqa: E402


@pytest.fixture
def fleet_settings(monkeypatch, tmp_path):
    def apply(**values):
        base = {
            "artifact_root": str(tmp_path / "artifacts"),
            "state_root": str(tmp_path / "state"),
        }
        monkeypatch.setattr(
            security_fleet_assess, "settings", replace(security_fleet_assess.settings, **{**base, **values})
        )

    apply()
    return apply


async def register_repository(engine, image, slug="example-org/app", branch="main", command="make test"):
    async with engine.begin() as conn:
        repository = (
            await conn.execute(
                text("""INSERT INTO security_repositories (repo_slug, branch, verification_command, created_by)
                        VALUES (:slug, :branch, :command, 't') RETURNING id"""),
                {"slug": slug, "branch": branch, "command": command},
            )
        ).scalar_one()
        await conn.execute(
            text("UPDATE security_fleet_images SET repository_id = :r WHERE image_id = :i"),
            {"r": repository, "i": image},
        )


async def by_id(engine):
    async with engine.connect() as conn:
        rows = await conn.execute(text("SELECT * FROM security_fleet_assessments ORDER BY id"))
        return {r.id: r for r in rows}


async def fleet_sessions(engine):
    async with engine.connect() as conn:
        rows = await conn.execute(
            text("""SELECT s.*, w.name AS workspace_name, w.base_branch, w.ephemeral, w.created_by AS workspace_by
                    FROM agent_sessions s JOIN agent_workspaces w ON w.id = s.workspace_id ORDER BY s.id""")
        )
        return list(rows)


async def fleet_events(engine):
    async with engine.connect() as conn:
        rows = await conn.execute(text("SELECT * FROM security_fleet_assessment_events ORDER BY id"))
        return [(r.assessment_id, r.status, r.detail) for r in rows]


async def finish(engine, session_id, status="succeeded", error=None):
    async with engine.begin() as conn:
        await conn.execute(
            text("UPDATE agent_sessions SET status = :s, error = :e WHERE id = :id"),
            {"s": status, "e": error, "id": session_id},
        )


def artifact(tmp_path, session_id, *items):
    directory = tmp_path / "artifacts" / str(session_id)
    directory.mkdir(parents=True, exist_ok=True)
    (directory / "fleet-assessment.json").write_text(json.dumps({"items": list(items)}))
    state = tmp_path / "state" / str(session_id)
    state.mkdir(parents=True, exist_ok=True)
    (state / "checkout_baseline.json").write_text(json.dumps({"checkout_sha": "a" * 40}))


def rated_item(assessment_id, rating="urgent", hosts=("a.example.org",), questions=()):
    return {
        "assessment_id": assessment_id,
        "rating": rating,
        "rationale": "The exposed service runs the vulnerable library version as deployed.",
        "recommended_action": "Upgrade the package to the fixed release and redeploy.",
        "affected_hosts": list(hosts),
        "questions": list(questions),
        "commit_sha": None,
    }


async def queue_all():
    for batch in await security_fleet_assess.due_batches():
        await security_fleet_assess.queue_batch(batch)


DIRECT = f"registry.example.org/app@{IMG2} (debian 12)"
SBOM = f"/scans/{IMG}.cdx.json (debian 12)"


async def test_rescan_queues_only_changed_image_evidence(database, fleet_settings, tmp_path):
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    first, second = "CVE-2099-0001", "CVE-2099-0002"
    findings = [vuln(first, "CRITICAL"), vuln(second, "CRITICAL")]
    await security_scans.ingest_scan(scan(findings, target=DIRECT), "t")
    assert await security_fleet.sync_assessments() == 2
    await queue_all()
    rows = await assessments(database)
    session = rows[first].session_id
    assert rows[second].session_id == session

    await security_scans.ingest_scan(scan(findings, target=SBOM, at=T0 + timedelta(hours=1)), "t")
    assert await security_fleet.sync_assessments() == 0
    artifact(tmp_path, session, *(rated_item(row.id) for row in rows.values()))
    await finish(database, session)
    await security_fleet_assess.reconcile_fleet()
    assert await security_fleet.sync_assessments() == 0
    assert await security_fleet_assess.due_batches() == []
    assert (await pair_evidence(first, "libc", "1.0"))["subjects"][0]["findings"][0]["target"] == SBOM

    findings[1]["FixedVersion"] = "1.2"
    await security_scans.ingest_scan(scan(findings, target=DIRECT, at=T0 + timedelta(hours=2)), "t")
    assert await security_fleet.sync_assessments() == 1
    [batch] = await security_fleet_assess.due_batches()
    assert batch["assessment_ids"] == [rows[second].id]


async def test_newer_scan_already_rated_by_the_batch_needs_no_second_session(database, fleet_settings, tmp_path):
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    vid = "CVE-2099-0001"
    await report(IMG, vuln(vid, "HIGH"))
    await security_fleet.sync_assessments()
    await report(IMG, vuln(vid, "CRITICAL"), at=T0 + timedelta(hours=1))
    await queue_all()
    row = (await assessments(database))[vid]
    assert row.claimed_fingerprint != row.evidence_fingerprint
    artifact(tmp_path, row.session_id, rated_item(row.id))
    await finish(database, row.session_id)
    await security_fleet_assess.reconcile_fleet()
    assert await security_fleet.sync_assessments() == 0
    assert await security_fleet_assess.due_batches() == []
    assert (await assessments(database))[vid].evidence_fingerprint == row.claimed_fingerprint


async def test_fingerprint_upgrade_preserves_matching_claims_ratings_overrides_and_retry_time(database):
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    ids = ["CVE-2099-0001", "CVE-2099-0002", "CVE-2099-0003"]
    findings = [vuln(i, "HIGH") for i in ids]
    await security_scans.ingest_scan(scan(findings, target=DIRECT), "t")
    await security_fleet.sync_assessments()
    override = {"rating": "low", "reason": "verified"}
    for vid, status in zip(ids, ("rated", "analyzing", "failed")):
        evidence = await pair_evidence(vid, "libc", "1.0")
        legacy = security_fleet._raw_fingerprint(evidence)
        await rate(database, vid, "urgent" if status == "rated" else None, override=override, status=status)
        async with database.begin() as conn:
            await conn.execute(
                text("""UPDATE security_fleet_assessments SET evidence_fingerprint = :legacy,
                        claimed_fingerprint = :legacy, rated_fingerprint = CASE WHEN rating IS NULL THEN NULL
                            ELSE :legacy END WHERE advisory_id = :vid"""),
                {"legacy": legacy, "vid": vid},
            )
    before = await assessments(database)
    assert await security_fleet.sync_assessments() == 0
    await security_scans.ingest_scan(scan(findings, target=SBOM, at=T0 + timedelta(hours=1)), "t")
    assert await security_fleet.sync_assessments() == 0
    after = await assessments(database)
    for vid in ids:
        row = after[vid]
        assert row.claimed_fingerprint == row.evidence_fingerprint != before[vid].evidence_fingerprint
        assert (row.status, row.override, row.updated_at) == (before[vid].status, override, before[vid].updated_at)
    assert security_fleet_views.current_rating(after[ids[0]]._mapping) == "urgent"
    assert after[ids[2]].rated_fingerprint is None
    assert await security_fleet_assess.due_batches() == []


async def test_critical_pairs_across_all_subjects_get_the_first_slots_and_separate_batches(database):
    hosts = [ok("a.example.org", IMG), ok("b.example.org", IMG2)]
    await security_fleet.ingest_inventory(snapshot(hosts, images=scanned(IMG, IMG2)), "t")
    high, shared, host_only = "CVE-2099-0001", "CVE-2099-0002", "CVE-2099-0003"
    await report(IMG, vuln(high, "HIGH"))
    await security_fleet.sync_assessments()
    await report(IMG, vuln(high, "HIGH"), vuln(shared, "HIGH"), at=T0 + timedelta(hours=1))
    await report(IMG2, vuln(shared, "CRITICAL"))
    await report("b.example.org", vuln(host_only, "CRITICAL"), kind="host")
    await security_fleet.sync_assessments()
    rows = await assessments(database)
    controls.current.return_value = controls.Controls(max_parallel_override=1)

    # The first image has only HIGH findings. The same package on a second image is critical.
    [batch] = await security_fleet_assess.due_batches()
    assert batch["subject_key"] == IMG and batch["assessment_ids"] == [rows[shared].id]
    await security_fleet_assess.queue_batch(batch)
    [session] = await fleet_sessions(database)
    assert (session.priority, session.priority_reason) == (90, "Critical fleet security assessment")
    assert await security_fleet_assess.due_batches() == []
    await finish(database, session.id, "running")
    [batch] = await security_fleet_assess.due_batches()
    assert batch["assessment_ids"] == [rows[host_only].id]
    await security_fleet_assess.queue_batch(batch)
    controls.current.return_value = controls.Controls(max_parallel_override=2)
    await queue_all()
    sessions = await fleet_sessions(database)
    assert [s.priority for s in sessions] == [90, 90, 75]
    assert task_snapshot(sessions[2])["assessment_ids"] == [rows[high].id]


async def test_full_waiting_queue_promotes_existing_critical_batches_without_recreating_them(database):
    await security_fleet.ingest_inventory(
        snapshot([ok("a.example.org", IMG, IMG2, IMG3)], images=scanned(IMG, IMG2, IMG3)), "t"
    )
    other = vuln("CVE-2099-0004", "HIGH")
    await report(IMG, vuln("CVE-2099-0000", "HIGH"))
    await report(IMG2, vuln("CVE-2099-0001", "HIGH"), other)
    await report(IMG3, vuln("CVE-2099-0002", "HIGH"))
    await security_fleet.sync_assessments()
    controls.current.return_value = controls.Controls(max_parallel_override=3)
    await queue_all()
    normal, promoted, manual = await fleet_sessions(database)
    assert (await next_queued_session())["id"] == normal.id
    async with database.begin() as conn:
        await conn.execute(
            text("UPDATE agent_sessions SET priority_reason = 'moved in the queue by admin' WHERE id = :id"),
            {"id": manual.id},
        )
    await report(IMG2, vuln("CVE-2099-0001", "CRITICAL"), other, at=T0 + timedelta(hours=1))
    await report(IMG3, vuln("CVE-2099-0002", "CRITICAL"), at=T0 + timedelta(hours=1))

    assert await security_fleet.sync_assessments() == 0
    assert await security_fleet_assess.due_batches() == []
    assert [(s.id, s.priority) for s in await fleet_sessions(database)] == [
        (normal.id, 75),
        (promoted.id, 90),
        (manual.id, 75),
    ]
    assert len(await fleet_events(database)) == 4
    assert (await next_queued_session())["id"] == promoted.id

    await report(IMG2, vuln("CVE-2099-0001", "HIGH"), other, at=T0 + timedelta(hours=2))
    await security_fleet.sync_assessments()
    assert (await next_queued_session())["id"] == normal.id


async def test_batches_share_one_subject_and_respect_max_active(database, fleet_settings):
    hosts = [ok("a.example.org", IMG), ok("b.example.org", IMG2), ok("c.example.org", packages={"zlib": "1.0"})]
    await security_fleet.ingest_inventory(snapshot(hosts, images=scanned(IMG, IMG2)), "t")
    await report(IMG, *[vuln(f"CVE-2026-{i:04d}", "CRITICAL", package=f"pkg{i:02d}") for i in range(27)])
    await report(IMG2, vuln("CVE-2026-0100", "CRITICAL"), vuln("CVE-2026-0200", "CRITICAL", package="zlib"))
    await report(
        "c.example.org",
        vuln("CVE-2026-0200", "CRITICAL", package="zlib"),
        vuln("CVE-2026-0300", "HIGH", package="zlib"),
        kind="host",
    )
    await security_fleet.sync_assessments()
    rows = await assessments(database)
    img = sorted(rows[f"CVE-2026-{i:04d}"].id for i in range(27))
    img2 = sorted([rows["CVE-2026-0100"].id, rows["CVE-2026-0200"].id])
    host = [rows["CVE-2026-0300"].id]

    batches = await security_fleet_assess.due_batches()
    # The pair on IMG2 and host c belongs to IMG2: image subjects come first.
    assert [(b["subject_kind"], b["subject_key"], b["assessment_ids"]) for b in batches] == [
        ("image", IMG, img[:25]),
        ("image", IMG, img[25:]),
        ("image", IMG2, img2),
        ("host", "c.example.org", host),
    ]

    async def add_sessions(*sessions):
        async with database.begin() as conn:
            workspace = (
                await conn.execute(
                    text("INSERT INTO agent_workspaces (name) VALUES (:n) RETURNING id"), {"n": str(sessions)}
                )
            ).scalar_one()
            for kind, status in sessions:
                await conn.execute(
                    text("INSERT INTO agent_sessions (workspace_id, status, trigger_kind) VALUES (:w, :s, :k)"),
                    {"w": workspace, "s": status, "k": kind},
                )

    async def due():
        return [b["assessment_ids"] for b in await security_fleet_assess.due_batches()]

    def ceiling(limit):
        controls.current.return_value = controls.Controls(max_parallel_override=limit)

    # The core has no local budget. Use the same heartbeat and overrides as the controls page.
    worker = worker_control.status.return_value
    worker_control.status.return_value = None
    assert await due() == []
    resources = worker_control.Resources(session_memory_mb=3072, budget_mb=6144)
    worker_control.status.return_value = replace(worker, resources=resources)
    assert await due() == [img[:25], img[25:]]
    controls.current.return_value = controls.Controls(max_parallel_override=3, session_memory_override=1536)
    assert await due() == [img[:25], img[25:], img2]
    worker_control.status.return_value = worker

    # Sessions that run or ended, and waiting sessions of other kinds, hold no batch back.
    ceiling(3)
    await add_sessions(
        ("security-fleet", "running"),
        ("security-fleet", "paused"),
        ("security-fleet", "succeeded"),
        ("security-analysis", "queued"),
    )
    assert await due() == [img[:25], img[25:], img2]

    # Each waiting fleet session takes one place; the pairs left over stay due.
    await add_sessions(("security-fleet", "queued"))
    assert await due() == [img[:25], img[25:]]
    await add_sessions(("security-fleet", "queued"), ("security-fleet", "queued"))
    assert await due() == []
    ceiling(4)
    assert await due() == [img[:25]]
    ceiling(0)
    assert await due() == []
    ceiling(10)

    # Only queued rows and rows that failed more than six hours ago are due.
    async with database.begin() as conn:
        await conn.execute(
            text("UPDATE security_fleet_assessments SET status = 'rated' WHERE id = ANY(:ids)"), {"ids": img}
        )
        await conn.execute(
            text(
                "UPDATE security_fleet_assessments SET status = 'failed', updated_at = now() - interval '7 hours'"
                " WHERE id = :id"
            ),
            {"id": img2[0]},
        )
        await conn.execute(
            text(
                "UPDATE security_fleet_assessments SET status = 'failed', updated_at = now() - interval '5 hours'"
                " WHERE id = :id"
            ),
            {"id": img2[1]},
        )
    assert [b["assessment_ids"] for b in await security_fleet_assess.due_batches()] == [img2[:1], host]


async def test_queue_batch_uses_registered_repository_or_none(database, fleet_settings):
    hosts = [ok("a.example.org", IMG), ok("b.example.org", IMG2), ok("c.example.org", packages={"zlib": "1.0"})]
    images = [{"image_id": IMG, "scan": "scanned", "repositories": ["registry.example.org/other/app"]}]
    await security_fleet.ingest_inventory(snapshot(hosts, images=images + scanned(IMG2)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL"), vuln("CVE-2026-0002", "CRITICAL", package="openssl"))
    await report(IMG2, vuln("CVE-2026-0003", "CRITICAL"))
    await report("c.example.org", vuln("CVE-2026-0004", "CRITICAL", package="zlib"), kind="host")
    await register_repository(database, IMG, branch="stable", command="make check")
    await security_fleet.sync_assessments()
    rows = await assessments(database)

    batches = await security_fleet_assess.due_batches()
    assert len(batches) == 3
    for batch in batches:
        await security_fleet_assess.queue_batch(batch)
    sessions = await fleet_sessions(database)
    assert len(sessions) == 3
    for session in sessions:
        assert (session.trigger_kind, session.status, session.no_push, session.open_pull_request) == (
            "security-fleet",
            "queued",
            True,
            False,
        )
        assert (session.priority, session.priority_reason) == (90, "Critical fleet security assessment")
        assert session.created_by == session.workspace_by == "LogosOSSAgent (security)"
        assert session.workspace_name == f"security-fleet-{session.id}" and session.ephemeral
        assert session.task.startswith(security_fleet_assess.FLEET_ANALYZE + "\nEvidence snapshot:\n")
    with_repository, without, host = sessions
    assert (with_repository.repo_url, with_repository.repo_slug, with_repository.verification_command) == (
        "https://github.com/example-org/app.git",
        "example-org/app",
        "make check",
    )
    assert with_repository.base_branch == "stable"
    for session in (without, host):
        assert (session.repo_url, session.repo_slug, session.verification_command) == (None, None, None)

    first = sorted([rows["CVE-2026-0001"].id, rows["CVE-2026-0002"].id])
    assert with_repository.trigger_ref == f"security-fleet:{first[0]}:{with_repository.id}"
    snapshot_json = json.loads(with_repository.task.split("\nEvidence snapshot:\n", 1)[1])
    assert snapshot_json["assessment_ids"] == first
    assert snapshot_json["checkout"] == "example-org/app"
    async with database.connect() as conn:
        expected = await security_fleet.pair_evidence(conn, "CVE-2026-0001", "libc", "1.0")
    listed = {a["assessment_id"]: a for a in snapshot_json["assessments"]}
    pair = listed[rows["CVE-2026-0001"].id]
    host_a = expected["subjects"][0]["hosts"][0]
    assert {k: pair[k] for k in ("advisory_id", "package", "installed_version", "known_exploited", "answers")} == {
        k: expected[k] for k in ("advisory_id", "package", "installed_version", "known_exploited", "answers")
    }
    assert pair["advisory"] == expected["advisory"] and pair["hosts"] == ["a.example.org"]
    assert pair["subjects"] == [{"refs": [f"image:{IMG}"], "findings": expected["subjects"][0]["findings"]}]
    facts = {k: v for k, v in host_a.items() if k not in ("key", "containers")}
    assert snapshot_json["host_groups"] == [
        {"hosts": ["a.example.org"], "facts": {**facts, "containers": {f"image:{IMG}": host_a["containers"]}}}
    ]
    assert json.loads(host.task.split("\nEvidence snapshot:\n", 1)[1])["checkout"] is None

    after = await by_id(database)
    for advisory in ("CVE-2026-0001", "CVE-2026-0002"):
        row = after[rows[advisory].id]
        assert (row.status, row.session_id, row.error) == ("analyzing", with_repository.id, None)
        assert row.claimed_fingerprint == row.evidence_fingerprint
        assert row.claimed_hosts == ["a.example.org"]
    assert after[rows["CVE-2026-0004"].id].claimed_hosts == ["c.example.org"]
    events = await fleet_events(database)
    assert sorted((e[0], e[1]) for e in events) == sorted((i, "analyzing") for i in after)
    assert all(e[2]["session_id"] == after[e[0]].session_id for e in events)

    # A batch that a concurrent poller already claimed is not claimed twice.
    for batch in batches:
        await security_fleet_assess.queue_batch(batch)
    assert len(await fleet_sessions(database)) == 3
    assert await security_fleet_assess.due_batches() == []


async def test_reconcile_records_rating_and_fingerprint(database, fleet_settings, tmp_path):
    hosts = [ok("a.example.org", IMG), ok("b.example.org", IMG)]
    await security_fleet.ingest_inventory(snapshot(hosts, images=scanned(IMG)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL"), vuln("CVE-2026-0002", "CRITICAL", package="openssl"))
    await security_fleet.sync_assessments()
    await queue_all()
    rows = await assessments(database)
    first, second = rows["CVE-2026-0001"], rows["CVE-2026-0002"]
    session_id = first.session_id
    unconfirmed = rated_item(
        second.id,
        "unconfirmed",
        hosts=["a.example.org", "b.example.org"],
        questions=[{"question": "Is the openssl CLI reachable from any container?", "hosts": ["b.example.org"]}],
    )
    artifact(tmp_path, session_id, rated_item(first.id), unconfirmed)

    # A session that is still running is left alone.
    await security_fleet_assess.reconcile_fleet()
    assert {r.status for r in (await by_id(database)).values()} == {"analyzing"}

    await finish(database, session_id)
    await security_fleet_assess.reconcile_fleet()
    after = await by_id(database)
    assert (after[first.id].status, after[first.id].rating, after[first.id].error) == ("rated", "urgent", None)
    assert after[second.id].rating == "unconfirmed"
    expected = dict(unconfirmed)
    del expected["assessment_id"]
    assert after[second.id].report == expected
    for row in after.values():
        assert row.rated_fingerprint == row.claimed_fingerprint == row.evidence_fingerprint
    rated = [(e[0], e[1], e[2]) for e in await fleet_events(database) if e[1] == "rated"]
    assert sorted(rated) == [
        (first.id, "rated", {"session_id": session_id, "rating": "urgent"}),
        (second.id, "rated", {"session_id": session_id, "rating": "unconfirmed"}),
    ]
    assert await security_fleet.sync_assessments() == 0
    await security_fleet_assess.reconcile_fleet()
    assert len(await fleet_events(database)) == 4


async def test_failed_session_fails_whole_batch_and_retries_later(database, fleet_settings, tmp_path):
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    await report(IMG, *[vuln(f"CVE-2026-000{i}", "CRITICAL", package=f"pkg{i}") for i in range(3)])
    await security_fleet.sync_assessments()
    await queue_all()
    rows = await by_id(database)
    ids = sorted(rows)
    session_id = rows[ids[0]].session_id
    # A concurrent change moved one row out of the session; reconcile must not clobber it.
    async with database.begin() as conn:
        await conn.execute(
            text("UPDATE security_fleet_assessments SET status = 'rated' WHERE id = :id"), {"id": ids[2]}
        )
    await finish(database, session_id, "failed", "Model provider unavailable")
    await security_fleet_assess.reconcile_fleet()
    after = await by_id(database)
    assert [(after[i].status, after[i].error) for i in ids[:2]] == [("failed", "Model provider unavailable")] * 2
    assert after[ids[2]].status == "rated" and after[ids[2]].error is None
    failed = [e for e in await fleet_events(database) if e[1] == "failed"]
    assert sorted(e[0] for e in failed) == ids[:2]
    assert failed[0][2] == {"session_id": session_id, "error": "Model provider unavailable"}

    assert await security_fleet_assess.due_batches() == []
    async with database.begin() as conn:
        await conn.execute(
            text("UPDATE security_fleet_assessments SET updated_at = now() - interval '7 hours' WHERE id = ANY(:ids)"),
            {"ids": ids[:2]},
        )
    # Failed pairs are retried one per session.
    assert [b["assessment_ids"] for b in await security_fleet_assess.due_batches()] == [ids[:1], ids[1:2]]

    # Queued again, as after new evidence, they share a session again.
    async with database.begin() as conn:
        await conn.execute(
            text("UPDATE security_fleet_assessments SET status = 'queued' WHERE id = ANY(:ids)"), {"ids": ids[:2]}
        )
    batches = await security_fleet_assess.due_batches()
    assert [b["assessment_ids"] for b in batches] == [ids[:2]]
    await security_fleet_assess.queue_batch(batches[0])
    retry = (await by_id(database))[ids[0]].session_id
    assert retry != session_id

    # An artifact naming a host outside the batch fails every item; nothing is stored.
    artifact(tmp_path, retry, rated_item(ids[0]), rated_item(ids[1], hosts=["z.example.org"]))
    await finish(database, retry)
    await security_fleet_assess.reconcile_fleet()
    after = await by_id(database)
    for i in ids[:2]:
        assert (after[i].status, after[i].rating) == ("failed", None)
        assert after[i].error.startswith("Invalid fleet assessment:") and len(after[i].error) <= 2000

    # A session that disappeared fails its rows too.
    async with database.begin() as conn:
        await conn.execute(
            text("UPDATE security_fleet_assessments SET updated_at = now() - interval '7 hours' WHERE id = ANY(:ids)"),
            {"ids": ids[:2]},
        )
    await queue_all()
    gone = (await by_id(database))[ids[0]].session_id
    async with database.begin() as conn:
        await conn.execute(text("DELETE FROM agent_sessions WHERE id = :id"), {"id": gone})
    await security_fleet_assess.reconcile_fleet()
    after = await by_id(database)
    assert (after[ids[0]].status, after[ids[0]].session_id) == ("failed", None)
    assert after[ids[0]].error == "Session ended or disappeared without a valid result"
    assert after[ids[1]].status == "analyzing"


async def test_evidence_change_during_session_is_requeued_after_reconcile(database, fleet_settings, tmp_path):
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL"))
    await security_fleet.sync_assessments()
    await queue_all()
    claimed = (await assessments(database))["CVE-2026-0001"]

    hosts = [ok("a.example.org", IMG), ok("b.example.org", IMG)]
    await security_fleet.ingest_inventory(snapshot(hosts, at=T0 + timedelta(hours=1)), "t")
    assert await security_fleet.sync_assessments() == 0
    moved = (await assessments(database))["CVE-2026-0001"]
    assert moved.status == "analyzing" and moved.evidence_fingerprint != claimed.claimed_fingerprint

    artifact(tmp_path, claimed.session_id, rated_item(claimed.id))
    await finish(database, claimed.session_id)
    await security_fleet_assess.reconcile_fleet()
    rated = (await assessments(database))["CVE-2026-0001"]
    assert (rated.status, rated.rating) == ("rated", "urgent")
    assert rated.rated_fingerprint == claimed.claimed_fingerprint != rated.evidence_fingerprint

    assert await security_fleet.sync_assessments() == 1
    requeued = (await assessments(database))["CVE-2026-0001"]
    assert (requeued.status, requeued.rating) == ("queued", "urgent")
    assert await security_fleet.sync_assessments() == 0


async def test_large_image_batch_is_split_under_the_task_cap(database, fleet_settings):
    hosts = [ok(f"h{i:02d}.example.org", IMG) for i in range(60)]
    await security_fleet.ingest_inventory(snapshot(hosts, images=scanned(IMG)), "t")
    text_of = "The parser mishandles crafted input and corrupts memory. " * 100
    await report(
        IMG,
        *[vuln(f"CVE-2026-{i:04d}", "CRITICAL", package=f"pkg{i:02d}", Description=text_of) for i in range(25)],
    )
    await security_fleet.sync_assessments()
    assert [len(b["assessment_ids"]) for b in await security_fleet_assess.due_batches()] == [25]

    for _ in range(10):
        batches = await security_fleet_assess.due_batches()
        if not batches:
            break
        for batch in batches:
            await security_fleet_assess.queue_batch(batch)
    sessions = await fleet_sessions(database)
    assert len(sessions) > 1
    for session in sessions:
        assert len(session.task.encode()) <= security_fleet_assess.TASK_LIMIT
        listed = json.loads(session.task.split("\nEvidence snapshot:\n", 1)[1])
        (group,) = listed["host_groups"]
        assert len(group["hosts"]) == 60 and list(group["facts"]["containers"]) == [f"image:{IMG}"]
    rows = await by_id(database)
    assert {r.status for r in rows.values()} == {"analyzing"}
    assert all(len(r.claimed_hosts) == 60 for r in rows.values())
    assert {r.session_id for r in rows.values()} == {session.id for session in sessions}


async def test_single_pair_over_the_task_cap_fails_alone(database, fleet_settings, monkeypatch):
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    await report(
        IMG,
        vuln("CVE-2026-0001", "CRITICAL", Description="d" * 12_000),
        vuln("CVE-2026-0002", "CRITICAL", package="openssl"),
        vuln("CVE-2026-0003", "CRITICAL", package="zlib"),
    )
    await security_fleet.sync_assessments()
    monkeypatch.setattr(security_fleet_assess, "TASK_LIMIT", len(security_fleet_assess.FLEET_ANALYZE) + 8_000)
    await queue_all()
    rows = await assessments(database)
    big = rows["CVE-2026-0001"]
    assert (big.status, big.error, big.session_id) == ("failed", "Evidence exceeds the session task limit", None)
    assert {rows[a].status for a in ("CVE-2026-0002", "CVE-2026-0003")} == {"analyzing"}
    assert rows["CVE-2026-0002"].session_id == rows["CVE-2026-0003"].session_id is not None
    assert (big.id, "failed", {"error": "Evidence exceeds the session task limit"}) in await fleet_events(database)
    (session,) = await fleet_sessions(database)
    assert len(session.task.encode()) <= security_fleet_assess.TASK_LIMIT


async def test_failed_pair_is_retried_alone(database, fleet_settings):
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    await report(IMG, *[vuln(f"CVE-2026-000{i}", "CRITICAL", package=f"pkg{i}") for i in range(4)])
    await security_fleet.sync_assessments()
    ids = sorted(await by_id(database))
    async with database.begin() as conn:
        await conn.execute(
            text("""UPDATE security_fleet_assessments SET status = 'failed', error = 'x',
                        updated_at = now() - interval '7 hours' WHERE id = ANY(:ids)"""),
            {"ids": ids[1:3]},
        )
    batches = await security_fleet_assess.due_batches()
    assert [b["assessment_ids"] for b in batches] == [[ids[0], ids[3]], [ids[1]], [ids[2]]]
    for batch in batches:
        await security_fleet_assess.queue_batch(batch)
    rows = await by_id(database)
    assert rows[ids[0]].session_id == rows[ids[3]].session_id
    assert len({rows[ids[0]].session_id, rows[ids[1]].session_id, rows[ids[2]].session_id}) == 3


async def test_host_package_pair_on_300_similar_hosts_fits_the_cap(database, fleet_settings):
    profiles = [
        {"groups": {"site": "north"}, "os": {"id": "debian", "version_id": "12"}, "kernel": "6.1.0-28-amd64"},
        {"groups": {"site": "south"}, "os": {"id": "debian", "version_id": "12"}, "kernel": "6.1.0-28-amd64"},
        {"groups": {"site": "north"}, "os": {"id": "ubuntu", "version_id": "24.04"}, "kernel": "6.8.0-51-generic"},
    ]
    keys = [f"host{i:03d}.example.org" for i in range(300)]
    hosts = [vm(key, coverage="ok", packages={"openssl": "3.0.0"}, **profiles[i % 3]) for i, key in enumerate(keys)]
    await security_fleet.ingest_inventory(snapshot(hosts), "t")
    finding = vuln("CVE-2026-0001", "CRITICAL", package="openssl", installed="3.0.0", FixedVersion="3.0.1")
    for key in keys:
        await report(key, finding, kind="host")
    await security_fleet.sync_assessments()

    await queue_all()
    (row,) = (await by_id(database)).values()
    assert (row.status, row.error) == ("analyzing", None)
    assert len(row.claimed_hosts) == 300
    (session,) = await fleet_sessions(database)
    assert len(session.task.encode()) <= security_fleet_assess.TASK_LIMIT
    listed = json.loads(session.task.split("\nEvidence snapshot:\n", 1)[1])
    assert sorted(len(g["hosts"]) for g in listed["host_groups"]) == [100, 100, 100]
    (pair,) = listed["assessments"]
    assert len(pair["subjects"]) == 1 and len(pair["subjects"][0]["refs"]) == 300 and len(pair["hosts"]) == 300


# --- admin answers and overrides ---

QUESTION = "Is the vulnerable service reachable from outside the example.org network?"
ANSWER = "No, it listens on the loopback interface only and the firewall drops the port."
REASON = "The edge proxy configuration blocks every request to the vulnerable endpoint."


async def unconfirmed_pair(engine, status="rated", override=None):
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL", Title="Overflow"))
    await security_fleet.sync_assessments()
    await rate(engine, "CVE-2026-0001", "unconfirmed", override, status=status)
    async with engine.begin() as conn:
        await conn.execute(
            text("UPDATE security_fleet_assessments SET report = jsonb_set(report, '{questions}', CAST(:q AS jsonb))"),
            {"q": json.dumps([{"question": QUESTION, "hosts": ["a.example.org"]}])},
        )
    return (await assessments(engine))["CVE-2026-0001"]


async def events_of(engine):
    async with engine.connect() as conn:
        return (await conn.execute(text("SELECT * FROM security_fleet_assessment_events ORDER BY id"))).all()


async def test_answer_requeues_and_is_evidence(database):
    override = {"rating": "low", "reason": REASON, "by": "admin"}
    before = await unconfirmed_pair(database, override=override)
    body = security_fleet_models.AnswerInput(question=f" {QUESTION} ", answer=ANSWER)
    assert await security_fleet.answer(before.id, body, "admin") is True

    after = (await assessments(database))["CVE-2026-0001"]
    assert (after.status, after.override, after.rating) == ("queued", None, "unconfirmed")
    assert after.evidence_fingerprint != before.evidence_fingerprint
    assert [(a["question"], a["answer"], a["by"]) for a in after.answers] == [(QUESTION, ANSWER, "admin")]
    async with database.connect() as conn:
        evidence = await security_fleet.pair_evidence(conn, "CVE-2026-0001", "libc", "1.0")
    assert evidence["answers"] == [{"question": QUESTION, "answer": ANSWER, "hosts": ["a.example.org"]}]
    assert security_fleet.evidence_fingerprint(evidence) == after.evidence_fingerprint
    assert [(e.status, e.created_by) for e in await events_of(database)] == [
        ("answered", "admin"),
        ("override_cleared", "LogosOSSAgent"),
    ]
    assert await security_fleet.sync_assessments() == 0


async def test_answer_keeps_its_host_scope_when_another_host_joins(database):
    before = await unconfirmed_pair(database)
    body = security_fleet_models.AnswerInput(question=QUESTION, answer=ANSWER)
    assert await security_fleet.answer(before.id, body, "admin") is True
    assert [a["hosts"] for a in (await assessments(database))["CVE-2026-0001"].answers] == [["a.example.org"]]

    later = snapshot([ok("a.example.org", IMG), ok("b.example.org", IMG)], at=T0 + timedelta(hours=1))
    await security_fleet.ingest_inventory(later, "t")
    await security_fleet.sync_assessments()
    async with database.connect() as conn:
        evidence = await security_fleet.pair_evidence(conn, "CVE-2026-0001", "libc", "1.0")
    hosts = {h["key"] for subject in evidence["subjects"] for h in subject["hosts"]}
    assert hosts == {"a.example.org", "b.example.org"}
    assert evidence["answers"] == [{"question": QUESTION, "answer": ANSWER, "hosts": ["a.example.org"]}]


async def test_answer_of_analyzing_pair_keeps_its_claim(database):
    before = await unconfirmed_pair(database, status="analyzing")
    async with database.begin() as conn:
        await conn.execute(text("UPDATE security_fleet_assessments SET claimed_fingerprint = evidence_fingerprint"))
    body = security_fleet_models.AnswerInput(question=QUESTION, answer=ANSWER)
    assert await security_fleet.answer(before.id, body, "admin") is True
    after = (await assessments(database))["CVE-2026-0001"]
    assert (after.status, after.session_id, after.claimed_fingerprint) == (
        "analyzing",
        None,
        before.evidence_fingerprint,
    )
    assert after.evidence_fingerprint != before.evidence_fingerprint
    assert after.rated_fingerprint == before.evidence_fingerprint


async def test_answer_must_address_a_current_question(database):
    before = await unconfirmed_pair(database)
    other = security_fleet_models.AnswerInput(question="Is some other fact true for example.org?", answer=ANSWER)
    with pytest.raises(ValueError, match="Answer one of the current questions"):
        await security_fleet.answer(before.id, other, "admin")
    async with database.begin() as conn:
        await conn.execute(text("UPDATE security_fleet_assessments SET report = '{}'"))
    with pytest.raises(ValueError, match="Answer one of the current questions"):
        await security_fleet.answer(before.id, security_fleet_models.AnswerInput(question=QUESTION, answer=ANSWER), "a")
    after = (await assessments(database))["CVE-2026-0001"]
    assert (after.answers, after.status) == ([], "rated") and await events_of(database) == []


async def test_override_sets_effective_rating_until_evidence_changes(database):
    pair = await unconfirmed_pair(database)
    body = security_fleet_models.OverrideInput(rating="low", reason=REASON)
    assert await security_fleet.set_override(pair.id, body, "admin") is True
    row = (await assessments(database))["CVE-2026-0001"]
    assert (row.status, row.rating) == ("rated", "unconfirmed")
    assert row.override["rating"] == "low" and row.override["by"] == "admin" and row.override["reason"] == REASON
    detail = await security_fleet_views.host_detail("a.example.org")
    assert detail["findings"][0]["effective_rating"] == "low"

    hosts = [ok("a.example.org", IMG), ok("b.example.org", IMG)]
    await security_fleet.ingest_inventory(snapshot(hosts, at=T0 + timedelta(hours=1)), "t")
    await security_fleet.sync_assessments()
    row = (await assessments(database))["CVE-2026-0001"]
    assert (row.status, row.override) == ("queued", None)
    assert [e.status for e in await events_of(database)] == ["override", "override_cleared"]


async def test_override_after_an_unsynced_evidence_change_survives_the_next_sync(database):
    pair = await unconfirmed_pair(database)
    hosts = [ok("a.example.org", IMG), ok("b.example.org", IMG)]
    await security_fleet.ingest_inventory(snapshot(hosts, at=T0 + timedelta(hours=1)), "t")

    body = security_fleet_models.OverrideInput(rating="low", reason=REASON)
    assert await security_fleet.set_override(pair.id, body, "admin") is True
    row = (await assessments(database))["CVE-2026-0001"]
    evidence = await pair_evidence("CVE-2026-0001", "libc", "1.0")
    assert row.evidence_fingerprint == security_fleet.evidence_fingerprint(evidence) != pair.evidence_fingerprint
    assert (row.status, row.override["rating"]) == ("queued", "low")

    assert await security_fleet.sync_assessments() == 0
    row = (await assessments(database))["CVE-2026-0001"]
    assert (row.status, row.override["rating"]) == ("queued", "low")
    assert [e.status for e in await events_of(database)] == ["override"]


async def test_description_change_keeps_fingerprint_and_override(database):
    override = {"rating": "low", "reason": REASON, "by": "admin"}
    pair = await unconfirmed_pair(database, override=override)
    later = T0 + timedelta(hours=1)
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL", Title="Overflow", Description="Reworded text."), at=later)
    assert await security_fleet.sync_assessments() == 0

    row = (await assessments(database))["CVE-2026-0001"]
    assert (row.evidence_fingerprint, row.status, row.override) == (pair.evidence_fingerprint, "rated", override)
    assert await events_of(database) == []
    evidence = await pair_evidence("CVE-2026-0001", "libc", "1.0")
    assert evidence["advisory"] == {"title": "Overflow", "description": "Reworded text."}

    await report(IMG, vuln("CVE-2026-0001", "CRITICAL", Title="Heap overflow"), at=later + timedelta(hours=1))
    assert await security_fleet.sync_assessments() == 1
    assert (await assessments(database))["CVE-2026-0001"].override is None


async def test_clear_override_writes_event_and_refuses_when_none(database):
    pair = await unconfirmed_pair(database)
    with pytest.raises(ValueError, match="no override"):
        await security_fleet.clear_override(pair.id, "admin")
    await security_fleet.set_override(
        pair.id, security_fleet_models.OverrideInput(rating="low", reason=REASON), "admin"
    )
    assert await security_fleet.clear_override(pair.id, "admin2") is True
    assert (await assessments(database))["CVE-2026-0001"].override is None
    assert [(e.status, e.created_by) for e in await events_of(database)] == [
        ("override", "admin"),
        ("override_removed", "admin2"),
    ]


async def test_override_of_analyzing_pair_keeps_status(database):
    pair = await unconfirmed_pair(database, status="analyzing")
    await security_fleet.set_override(pair.id, security_fleet_models.OverrideInput(rating="low", reason=REASON), "a")
    row = (await assessments(database))["CVE-2026-0001"]
    assert (row.status, row.session_id, row.override["rating"]) == ("analyzing", None, "low")


async def client_as(principal):
    main.app.dependency_overrides[auth.current_principal] = lambda: principal
    return httpx.AsyncClient(transport=httpx.ASGITransport(app=main.app), base_url="http://test")


async def test_fleet_assessment_action_routes(database):
    admin = auth.Principal("admin-subject", "admin", frozenset({"logos_admin"}))
    pair = await unconfirmed_pair(database)
    base = f"/security/fleet/assessments/{pair.id}"
    try:
        async with await client_as(admin) as client:
            bad = await client.post(f"{base}/answers", json={"question": "x" * 25, "answer": ANSWER})
            assert (bad.status_code, bad.json()["detail"]) == (422, "Answer one of the current questions")
            assert (await client.post(f"{base}/answers", json={"question": QUESTION, "answer": ANSWER})).json() == {
                "ok": True
            }
            body = {"rating": "low", "reason": REASON}
            assert (await client.post(f"{base}/override", json=body)).status_code == 200
            assert (await client.post(f"{base}/override", json={**body, "rating": "bogus"})).status_code == 422
            assert (await client.delete(f"{base}/override")).status_code == 200
            assert (await client.delete(f"{base}/override")).status_code == 409
            events = (await client.get(f"{base}/events")).json()
            assert [e["status"] for e in events] == ["override_removed", "override", "answered"]
            assert events[0]["created_by"] == "admin" and events[2]["detail"]["answer"] == ANSWER
    finally:
        main.app.dependency_overrides.clear()


async def test_unknown_assessment_is_404(database):
    admin = auth.Principal("admin-subject", "admin", frozenset({"logos_admin"}))
    base = "/security/fleet/assessments/999999"
    try:
        async with await client_as(admin) as client:
            answer = {"question": QUESTION, "answer": ANSWER}
            assert (await client.post(f"{base}/answers", json=answer)).status_code == 404
            assert (await client.post(f"{base}/override", json={"rating": "low", "reason": REASON})).status_code == 404
            assert (await client.delete(f"{base}/override")).status_code == 404
            assert (await client.get(f"{base}/events")).status_code == 404
    finally:
        main.app.dependency_overrides.clear()


async def test_ingest_key_cannot_answer_or_override(database):
    key = auth.Principal("key:7", "key:7", frozenset({"security_ingest"}))
    pair = await unconfirmed_pair(database)
    base = f"/security/fleet/assessments/{pair.id}"
    try:
        async with await client_as(key) as client:
            answer = {"question": QUESTION, "answer": ANSWER}
            assert (await client.post(f"{base}/answers", json=answer)).status_code == 403
            assert (await client.post(f"{base}/override", json={"rating": "low", "reason": REASON})).status_code == 403
            assert (await client.delete(f"{base}/override")).status_code == 403
            assert (await client.get(f"{base}/events")).status_code == 403
    finally:
        main.app.dependency_overrides.clear()
    with pytest.raises(auth.HTTPException) as refused:
        await auth.require_agent_operator(key)
    assert refused.value.status_code == 403
    row = (await assessments(database))["CVE-2026-0001"]
    assert (row.answers, row.override) == ([], None) and await events_of(database) == []


async def test_whitespace_only_answer_or_reason_is_rejected(database):
    admin = auth.Principal("admin-subject", "admin", frozenset({"logos_admin"}))
    pair = await unconfirmed_pair(database)
    base = f"/security/fleet/assessments/{pair.id}"
    try:
        async with await client_as(admin) as client:
            blank = {"question": QUESTION, "answer": " " * 25}
            assert (await client.post(f"{base}/answers", json=blank)).status_code == 422
            assert (
                await client.post(f"{base}/override", json={"rating": "not_relevant", "reason": " " * 25})
            ).status_code == 422
    finally:
        main.app.dependency_overrides.clear()
    row = (await assessments(database))["CVE-2026-0001"]
    assert (row.answers, row.override) == ([], None) and await events_of(database) == []


# --- exposure evidence ---

FIREWALL = {
    "active": True,
    "default_incoming": "deny",
    "filters_published_ports": False,
    "rules": [{"action": "allow", "protocol": "tcp", "port": "443"}],
}


def exposed(networks_db=("app_default",), **extra):
    """A host whose database publishes nothing and shares a network with the web app only."""
    return vm(
        "a.example.org",
        coverage="ok",
        containers=[
            {"name": "app-db-1", "image_id": IMG, "published_ports": [], "networks": list(networks_db)},
            {
                "name": "app-web-1",
                "image_id": IMG2,
                "published_ports": [{"container_port": 3000, "host_port": 443}],
                "networks": ["proxy", "app_default"],
            },
            {"name": "edge-1", "image_id": IMG3, "networks": ["proxy"]},
            {"name": "legacy-1", "image_id": IMG4},
        ],
        **extra,
    )


async def container_rows(engine):
    async with engine.connect() as conn:
        rows = await conn.execute(text("SELECT name, published_ports, networks FROM security_fleet_containers"))
        return {r.name: (r.published_ports, r.networks) for r in rows}


async def test_unreported_exposure_is_sql_null_and_reported_is_kept(database):
    await security_fleet.ingest_inventory(snapshot([exposed(firewall=FIREWALL)]), "t")
    rows = await container_rows(database)
    assert rows["legacy-1"] == (None, None)
    assert rows["app-db-1"] == ([], ["app_default"])
    assert rows["app-web-1"] == (
        [{"container_port": 3000, "protocol": "tcp", "host_ip": None, "host_port": 443}],
        ["app_default", "proxy"],
    )
    async with database.connect() as conn:
        facts = (await conn.execute(text("SELECT facts FROM security_fleet_hosts"))).scalar_one()
    assert facts["firewall"]["rules"] == [
        {"direction": "in", "action": "allow", "protocol": "tcp", "port": "443", "source": "any", "destination": "any"}
    ]


async def test_host_without_firewall_has_no_firewall_fact(database):
    await security_fleet.ingest_inventory(snapshot([vm("a.example.org")]), "t")
    async with database.connect() as conn:
        facts = (await conn.execute(text("SELECT facts FROM security_fleet_hosts"))).scalar_one()
    assert "firewall" not in facts


async def test_same_exposure_in_another_order_is_unchanged(database):
    await security_fleet.ingest_inventory(snapshot([exposed(firewall=FIREWALL)]), "t")
    before = await host_rows(database)
    reordered = exposed(firewall=FIREWALL)
    reordered["containers"][1]["networks"] = ["app_default", "proxy", "proxy"]
    result = await security_fleet.ingest_inventory(snapshot([reordered], at=T0 + timedelta(hours=1)), "t")
    assert result["updated"] == 0
    assert (await host_rows(database))["a.example.org"].updated_at == before["a.example.org"].updated_at


async def test_exposure_reaches_the_evidence_with_peers(database):
    images = scanned(IMG, IMG2, IMG3, IMG4)
    await security_fleet.ingest_inventory(snapshot([exposed(firewall=FIREWALL)], images=images), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL", package="postgresql"))
    await report(IMG4, vuln("CVE-2026-0002", "CRITICAL", package="legacy"))

    evidence = await pair_evidence("CVE-2026-0001", "postgresql", "1.0")
    [host] = evidence["subjects"][0]["hosts"]
    assert host["firewall"]["filters_published_ports"] is False
    assert host["containers"] == [
        {
            "name": "app-db-1",
            "image_ref": None,
            "compose_project": None,
            "compose_service": None,
            "published_ports": [],
            "networks": [{"name": "app_default", "peers": ["app-web-1"], "unknown_peers": 1}],
        }
    ]
    legacy = (await pair_evidence("CVE-2026-0002", "legacy", "1.0"))["subjects"][0]["hosts"][0]["containers"][0]
    assert "published_ports" not in legacy and "networks" not in legacy


async def test_evidence_without_exposure_has_no_exposure_keys(database):
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL"))
    [host] = (await pair_evidence("CVE-2026-0001", "libc", "1.0"))["subjects"][0]["hosts"]
    assert set(host) == {"key", "kind", "groups", "os", "kernel", "containers"}
    assert set(host["containers"][0]) == {"name", "image_ref", "compose_project", "compose_service"}


async def test_swapped_overlapping_firewall_rules_requeue_the_pair_and_clear_its_override(database):
    deny = {"action": "deny", "protocol": "tcp", "port": "5432"}
    allow = {"action": "allow"}
    blocked = {"active": True, "default_incoming": "deny", "filters_published_ports": True, "rules": [deny, allow]}
    await security_fleet.ingest_inventory(snapshot([exposed(firewall=blocked)], images=scanned(IMG)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL"))
    await security_fleet.sync_assessments()
    override = {"rating": "low", "reason": "The firewall drops the database port.", "by": "admin"}
    await rate(database, "CVE-2026-0001", "urgent", override)
    before = (await assessments(database))["CVE-2026-0001"]

    opened = {**blocked, "rules": [allow, deny]}
    await security_fleet.ingest_inventory(snapshot([exposed(firewall=opened)], at=T0 + timedelta(hours=1)), "t")
    assert await security_fleet.sync_assessments() == 1

    after = (await assessments(database))["CVE-2026-0001"]
    assert after.evidence_fingerprint != before.evidence_fingerprint
    assert (after.status, after.override) == ("queued", None)
    assert [(e.status, e.detail["override"]) for e in await events_of(database)] == [("override_cleared", override)]
    [host] = (await pair_evidence("CVE-2026-0001", "libc", "1.0"))["subjects"][0]["hosts"]
    assert [rule["action"] for rule in host["firewall"]["rules"]] == ["allow", "deny"]


async def test_omitted_firewall_rules_stay_unknown_and_differ_from_none(database):
    unknown = {"active": True, "default_incoming": "deny"}
    await security_fleet.ingest_inventory(snapshot([exposed(firewall=unknown)], images=scanned(IMG)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL"))
    async with database.connect() as conn:
        facts = (await conn.execute(text("SELECT facts FROM security_fleet_hosts"))).scalar_one()
    assert "rules" in facts["firewall"] and facts["firewall"]["rules"] is None
    [host] = (await pair_evidence("CVE-2026-0001", "libc", "1.0"))["subjects"][0]["hosts"]
    assert host["firewall"]["rules"] is None
    await security_fleet.sync_assessments()
    await rate(database, "CVE-2026-0001", "unconfirmed")

    none = {**unknown, "rules": []}
    await security_fleet.ingest_inventory(snapshot([exposed(firewall=none)], at=T0 + timedelta(hours=1)), "t")
    assert await security_fleet.sync_assessments() == 1
    [host] = (await pair_evidence("CVE-2026-0001", "libc", "1.0"))["subjects"][0]["hosts"]
    assert host["firewall"]["rules"] == []


async def test_unknown_networks_mark_peers_incomplete_until_reported_empty(database):
    def isolated(other_networks):
        other = {"name": "batch-1", "image_id": IMG2}
        if other_networks is not None:
            other["networks"] = other_networks
        db = {"name": "app-db-1", "image_id": IMG, "published_ports": [], "networks": ["app"]}
        return vm("a.example.org", coverage="ok", containers=[db, other])

    await security_fleet.ingest_inventory(snapshot([isolated(None)], images=scanned(IMG, IMG2)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL"))
    await security_fleet.sync_assessments()
    await rate(database, "CVE-2026-0001", "unconfirmed")
    [db] = (await pair_evidence("CVE-2026-0001", "libc", "1.0"))["subjects"][0]["hosts"][0]["containers"]
    assert db["networks"] == [{"name": "app", "peers": [], "unknown_peers": 1}]

    await security_fleet.ingest_inventory(snapshot([isolated([])], at=T0 + timedelta(hours=1)), "t")
    assert await security_fleet.sync_assessments() == 1
    [db] = (await pair_evidence("CVE-2026-0001", "libc", "1.0"))["subjects"][0]["hosts"][0]["containers"]
    assert db["networks"] == [{"name": "app", "peers": []}]


async def test_reported_exposure_requeues_the_pair_and_new_peers_do_too(database):
    bare = exposed()
    for item in bare["containers"]:
        item.pop("published_ports", None)
        item.pop("networks", None)
    await security_fleet.ingest_inventory(snapshot([bare], images=scanned(IMG)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL"))
    await security_fleet.sync_assessments()
    await rate(database, "CVE-2026-0001", "urgent")

    await security_fleet.ingest_inventory(snapshot([exposed()], at=T0 + timedelta(hours=1)), "t")
    assert await security_fleet.sync_assessments() == 1
    await rate(database, "CVE-2026-0001", "low")

    joined = exposed()
    joined["containers"].append({"name": "app-worker-1", "image_id": IMG3, "networks": ["app_default"]})
    await security_fleet.ingest_inventory(snapshot([joined], at=T0 + timedelta(hours=2)), "t")
    assert await security_fleet.sync_assessments() == 1
    evidence = await pair_evidence("CVE-2026-0001", "libc", "1.0")
    networks = evidence["subjects"][0]["hosts"][0]["containers"][0]["networks"]
    assert networks == [{"name": "app_default", "peers": ["app-web-1", "app-worker-1"], "unknown_peers": 1}]


# --- standing facts ---

from app import security_fleet_notes  # noqa: E402
from app.security_fleet_models import NoteInput  # noqa: E402

NOTE = "The database publishes no port and only the application connects."


async def test_note_schema_enforces_a_coherent_scope(database):
    insert = (
        "INSERT INTO security_fleet_notes ({columns}, fact, created_by, updated_by) VALUES ({values}, 'f', 'a', 'a')"
    )
    for columns, values in (
        ("compose_service", "'db'"),
        ("group_name", "'cluster'"),
        ("host_key, compose_service", "'a.example.org', 'db'"),
    ):
        await rejected(database, insert.format(columns=columns, values=values))


async def test_notes_reach_the_evidence_of_matching_pairs_only(database):
    hosts = [ok("a.example.org", IMG), ok("b.example.org", IMG2)]
    await security_fleet.ingest_inventory(snapshot(hosts, images=scanned(IMG, IMG2)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL"))
    await report(IMG2, vuln("CVE-2026-0002", "CRITICAL"))
    await security_fleet.sync_assessments()
    override = {"rating": "low", "reason": "Mitigated by the edge proxy configuration.", "by": "admin"}
    await rate(database, "CVE-2026-0001", "urgent", override)
    await rate(database, "CVE-2026-0002", "urgent")
    before = await assessments(database)

    created = await security_fleet_notes.create(NoteInput(host="A.example.org", fact=NOTE), "admin")
    assert (created["host"], created["created_by"], created["updated_by"]) == ("a.example.org", "admin", "admin")
    assert created["hosts"] == ["a.example.org"]

    after = await assessments(database)
    assert after["CVE-2026-0001"].status == "queued" and after["CVE-2026-0001"].override is None
    assert after["CVE-2026-0002"].evidence_fingerprint == before["CVE-2026-0002"].evidence_fingerprint
    assert after["CVE-2026-0002"].status == "rated"
    evidence = await pair_evidence("CVE-2026-0001", "libc", "1.0")
    assert evidence["notes"] == [
        {"id": created["id"], "fact": NOTE, "scope": {"host": "a.example.org"}, "hosts": ["a.example.org"]}
    ]
    assert "notes" not in await pair_evidence("CVE-2026-0002", "libc", "1.0")


async def test_editing_and_deleting_a_note_requeue_its_pairs(database):
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL"))
    await security_fleet.sync_assessments()
    await rate(database, "CVE-2026-0001", "urgent")
    original = (await assessments(database))["CVE-2026-0001"].evidence_fingerprint

    note = await security_fleet_notes.create(NoteInput(image="registry.example.org/app0:2", fact=NOTE), "admin")
    assert note["image"] == "registry.example.org/app0"
    with_note = (await assessments(database))["CVE-2026-0001"].evidence_fingerprint
    assert with_note != original
    await rate(database, "CVE-2026-0001", "low")

    edited = await security_fleet_notes.update(
        note["id"], NoteInput(image="registry.example.org/app0", fact=NOTE + " Checked."), "second"
    )
    assert (edited["created_by"], edited["updated_by"]) == ("admin", "second")
    row = (await assessments(database))["CVE-2026-0001"]
    assert row.status == "queued" and row.evidence_fingerprint not in (original, with_note)

    assert await security_fleet_notes.delete(note["id"]) is True
    assert (await assessments(database))["CVE-2026-0001"].evidence_fingerprint == original
    assert await security_fleet_notes.delete(note["id"]) is False
    assert await security_fleet_notes.update(note["id"], NoteInput(host="a.example.org", fact=NOTE), "x") is None


async def test_note_listing_shows_the_hosts_each_note_matches(database):
    hosts = [
        ok("a.example.org", IMG, groups={"cluster": "cluster-a"}),
        ok("b.example.org", groups={"cluster": "cluster-b"}),
        ok("gone.example.org", IMG),
    ]
    await security_fleet.ingest_inventory(snapshot(hosts, images=scanned(IMG)), "t")
    await security_fleet.ingest_inventory(snapshot(hosts[:2], at=T0 + timedelta(hours=1)), "t")
    for body in (
        NoteInput(group_name="cluster", group_value="cluster-b", fact=NOTE),
        NoteInput(image="registry.example.org/app0", fact=NOTE),
        NoteInput(compose_project="nowhere", fact=NOTE),
    ):
        await security_fleet_notes.create(body, "admin")
    listing = await security_fleet_notes.listing()
    assert [n["hosts"] for n in listing] == [["b.example.org"], ["a.example.org"], []]


async def test_note_limit(database, monkeypatch):
    monkeypatch.setattr(security_fleet_notes, "MAX_NOTES", 1)
    await security_fleet_notes.create(NoteInput(host="a.example.org", fact=NOTE), "admin")
    with pytest.raises(security_fleet_notes.TooManyNotes):
        await security_fleet_notes.create(NoteInput(host="b.example.org", fact=NOTE), "admin")


async def test_note_routes(database):
    admin = auth.Principal("admin-subject", "admin", frozenset({"logos_admin"}))
    main.app.dependency_overrides[auth.current_principal] = lambda: admin
    try:
        async with httpx.AsyncClient(transport=httpx.ASGITransport(app=main.app), base_url="http://test") as client:
            created = await client.post("/security/fleet/notes", json={"compose_project": "app", "fact": NOTE})
            assert created.status_code == 201 and created.json()["created_by"] == "admin"
            note_id = created.json()["id"]
            assert (await client.post("/security/fleet/notes", json={"fact": NOTE})).status_code == 422
            changed = await client.put(f"/security/fleet/notes/{note_id}", json={"host": "a.example.org", "fact": NOTE})
            assert changed.json()["host"] == "a.example.org" and changed.json()["compose_project"] is None
            assert changed.json()["hosts"] == []
            listing = (await client.get("/security/fleet/notes")).json()
            assert [(n["id"], n["hosts"]) for n in listing] == [(note_id, [])]
            assert (
                await client.put("/security/fleet/notes/999", json={"host": "a.example.org", "fact": NOTE})
            ).status_code == 404
            assert (await client.delete(f"/security/fleet/notes/{note_id}")).status_code == 200
            assert (await client.delete(f"/security/fleet/notes/{note_id}")).status_code == 404
    finally:
        main.app.dependency_overrides.clear()


async def test_container_scoped_note_never_reaches_host_package_pairs(database):
    host = ok("a.example.org", IMG, packages={"openssl": "3.0.0"})
    await security_fleet.ingest_inventory(snapshot([host], images=scanned(IMG)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL"))
    await report("a.example.org", vuln("CVE-2026-0002", "CRITICAL", package="openssl", installed="3.0.0"), kind="host")
    await security_fleet_notes.create(NoteInput(image="registry.example.org/app0", fact=NOTE), "admin")
    assert [n["scope"] for n in (await pair_evidence("CVE-2026-0001", "libc", "1.0"))["notes"]] == [
        {"image": "registry.example.org/app0"}
    ]
    assert "notes" not in await pair_evidence("CVE-2026-0002", "openssl", "3.0.0")


async def test_note_is_kept_and_returned_when_the_sync_after_it_fails(database, monkeypatch, caplog):
    async def broken():
        raise RuntimeError("sync failed")

    monkeypatch.setattr(security_fleet, "sync_assessments", broken)
    with caplog.at_level("ERROR", logger="app.security_fleet_notes"):
        created = await security_fleet_notes.create(NoteInput(host="a.example.org", fact=NOTE), "admin")
    assert created["fact"] == NOTE
    assert [n["id"] for n in await security_fleet_notes.listing()] == [created["id"]]
    assert "next security poll" in caplog.text


async def test_facts_on_one_host_stay_within_the_budget(database, monkeypatch):
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    monkeypatch.setattr(security_fleet_notes, "HOST_BUDGET", 2 * len(NOTE.encode()) + 10)
    first = await security_fleet_notes.create(NoteInput(host="a.example.org", fact=NOTE), "admin")
    await security_fleet_notes.create(NoteInput(compose_project="nowhere", fact=NOTE), "admin")
    await security_fleet_notes.create(NoteInput(image="registry.example.org/app0", fact=NOTE), "admin")
    third = NoteInput(group_name="cluster", group_value="none", host="a.example.org", fact=NOTE)
    with pytest.raises(security_fleet_notes.OverBudget, match="a.example.org"):
        await security_fleet_notes.create(NoteInput(host="a.example.org", fact=NOTE), "admin")
    longer = NoteInput(host="a.example.org", fact=NOTE + " " + "x" * 20)
    with pytest.raises(security_fleet_notes.OverBudget):
        await security_fleet_notes.update(first["id"], longer, "admin")
    # A scope that matches no present host adds nothing to a host's load.
    await security_fleet_notes.create(third, "admin")
    # Rejected changes are rolled back.
    assert [n["fact"] for n in await security_fleet_notes.listing()] == [NOTE] * 4


async def test_notes_beyond_the_task_cap_are_left_out_largest_first(database, fleet_settings, monkeypatch):
    await security_fleet.ingest_inventory(snapshot([ok("a.example.org", IMG)], images=scanned(IMG)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL"))
    monkeypatch.setattr(security_fleet_notes, "HOST_BUDGET", 100_000)
    small = "Only the application connects to this database container."
    large = "L" * 1_900 + " Only the application connects to this database."
    for fact in (small, large, small + " Checked twice."):
        await security_fleet_notes.create(NoteInput(host="a.example.org", fact=fact), "admin")
    # Room for the pair and both small notes, but not for the large one as well.
    monkeypatch.setattr(security_fleet_assess, "TASK_LIMIT", len(security_fleet_assess.FLEET_ANALYZE) + 2_000)
    await queue_all()
    row = (await assessments(database))["CVE-2026-0001"]
    assert row.status == "analyzing"
    # The claim fingerprints the whole evidence, so the pair is not queued again for the left-out note.
    assert row.claimed_fingerprint == row.evidence_fingerprint
    (session,) = await fleet_sessions(database)
    assert len(session.task.encode()) <= security_fleet_assess.TASK_LIMIT
    snapshot_part = json.loads(session.task.split(security_fleet_assess.SNAPSHOT)[1])
    assert [n["fact"] for n in snapshot_part["notes"]] == [small, small + " Checked twice."]
    assert snapshot_part["assessments"][0]["omitted_notes"] == 1
    assert (row.id, "analyzing", {"session_id": session.id, "omitted_notes": 1}) in await fleet_events(database)


async def test_a_host_over_the_budget_blocks_only_changes_that_add_to_it(database, monkeypatch):
    await security_fleet.ingest_inventory(
        snapshot([ok("a.example.org", IMG), ok("b.example.org")], images=scanned(IMG)), "t"
    )
    first = await security_fleet_notes.create(NoteInput(host="a.example.org", fact=NOTE + " " + "x" * 40), "admin")
    await security_fleet_notes.create(NoteInput(host="a.example.org", fact=NOTE), "admin")
    # The budget shrinks below what a.example.org already holds.
    monkeypatch.setattr(security_fleet_notes, "HOST_BUDGET", len(NOTE.encode()) + 10)
    assert (await security_fleet_notes.create(NoteInput(host="b.example.org", fact=NOTE), "admin"))["hosts"] == [
        "b.example.org"
    ]
    shorter = await security_fleet_notes.update(first["id"], NoteInput(host="a.example.org", fact=NOTE + " x"), "admin")
    assert shorter["fact"] == NOTE + " x"
    with pytest.raises(security_fleet_notes.OverBudget, match="a.example.org"):
        await security_fleet_notes.update(first["id"], NoteInput(host="a.example.org", fact=NOTE + " xx"), "admin")
    with pytest.raises(security_fleet_notes.OverBudget, match="a.example.org"):
        await security_fleet_notes.create(NoteInput(host="a.example.org", fact=NOTE + " Again."), "admin")


# The fleet configuration repository: the security ingest team's single linked repository with a key.

from app import security_fleet_config  # noqa: E402

CONFIG_SLUG = "example-org/fleet-config"
CONFIG_URL = "https://github.com/example-org/fleet-config.git"


async def link_repository(conn, team=3, slug=CONFIG_SLUG, key="encrypted", revoked=False) -> int:
    link_id = (
        await conn.execute(
            text("""INSERT INTO team_repositories (team_id, repo_url, repo_slug)
                    VALUES (:team, :url, :slug) RETURNING id"""),
            {"team": team, "url": f"https://github.com/{slug}.git", "slug": slug},
        )
    ).scalar_one()
    if key is not None:
        await conn.execute(
            text("""INSERT INTO team_repository_credentials (team_repository_id, encrypted_private_key, revoked_at)
                    VALUES (:id, :key, CASE WHEN :revoked THEN now() END)"""),
            {"id": link_id, "key": key, "revoked": revoked},
        )
    return link_id


def ingest_team(monkeypatch, team):
    monkeypatch.setattr(
        security_fleet_config,
        "settings",
        replace(security_fleet_config.settings, security_ingest_team_id=team),
    )


@pytest.mark.parametrize(
    "links,key,revoked,reason",
    [
        (0, "encrypted", False, "no_link"),
        (2, "encrypted", False, "several_links"),
        (1, None, False, "no_key"),
        (1, "", False, "no_key"),
        (1, "encrypted", True, "no_key"),
    ],
)
async def test_configuration_link_names_why_there_is_none(database, monkeypatch, links, key, revoked, reason):
    ingest_team(monkeypatch, 3)
    async with database.begin() as conn:
        await link_repository(conn, team=4, slug="example-org/other")
        for number in range(links):
            await link_repository(conn, slug=f"{CONFIG_SLUG}-{number}", key=key, revoked=revoked)
        assert await security_fleet_config.configuration_link(conn) == {"link": None, "reason": reason}


async def test_configuration_link_is_the_ingest_teams_single_keyed_link(database, monkeypatch):
    ingest_team(monkeypatch, 3)
    async with database.begin() as conn:
        await link_repository(conn, team=4, slug="example-org/other")
        link_id = await link_repository(conn)
        assert await security_fleet_config.configuration_link(conn) == {
            "link": {"id": link_id, "repo_slug": CONFIG_SLUG, "repo_url": CONFIG_URL, "branch": "main"},
            "reason": None,
        }


async def test_configuration_link_without_an_ingest_team(database, monkeypatch):
    ingest_team(monkeypatch, None)
    async with database.begin() as conn:
        await link_repository(conn)
        assert await security_fleet_config.configuration_link(conn) == {"link": None, "reason": "no_ingest_team"}


async def test_fleet_overview_states_the_configuration_repository(database, monkeypatch):
    ingest_team(monkeypatch, 3)
    async with database.begin() as conn:
        await link_repository(conn)
    view = await security_fleet_views.overview()
    assert view["configuration_repository"] == {"repo_slug": CONFIG_SLUG, "branch": "main"}
    assert view["configuration_reason"] is None
    ingest_team(monkeypatch, None)
    view = await security_fleet_views.overview()
    assert (view["configuration_repository"], view["configuration_reason"]) == (None, "no_ingest_team")


def task_snapshot(session) -> dict:
    return json.loads(session.task.split(security_fleet_assess.SNAPSHOT, 1)[1])


async def queued_sessions(engine) -> list:
    await queue_all()
    return await fleet_sessions(engine)


async def three_batches(engine):
    """An image with its own repository, an image without one, and a host package, each due."""
    hosts = [ok("a.example.org", IMG), ok("b.example.org", IMG2), ok("c.example.org", packages={"zlib": "1.0"})]
    await security_fleet.ingest_inventory(snapshot(hosts, images=scanned(IMG, IMG2)), "t")
    await report(IMG, vuln("CVE-2026-0001", "CRITICAL"))
    await report(IMG2, vuln("CVE-2026-0003", "CRITICAL"))
    await report("c.example.org", vuln("CVE-2026-0004", "CRITICAL", package="zlib"), kind="host")
    await register_repository(engine, IMG, slug="example-org/image-source")
    await security_fleet.sync_assessments()


async def test_batches_without_a_repository_get_the_configuration_checkout(database, fleet_settings, monkeypatch):
    ingest_team(monkeypatch, 3)
    async with database.begin() as conn:
        link_id = await link_repository(conn)
        await conn.execute(text("UPDATE team_repositories SET branch = 'production' WHERE id = :id"), {"id": link_id})
    await three_batches(database)
    own, without, host = await queued_sessions(database)
    assert (own.repo_slug, own.team_repository_id) == ("example-org/image-source", None)
    assert task_snapshot(own)["checkout_kind"] == "image_source"
    assert not own.trigger_ref.endswith(":configuration")
    for session in (without, host):
        assert (session.repo_url, session.repo_slug, session.team_repository_id) == (CONFIG_URL, CONFIG_SLUG, link_id)
        # Survives the link being deleted, which sets team_repository_id to NULL.
        assert session.trigger_ref == f"security-fleet:{session.trigger_ref.split(':')[1]}:{session.id}:configuration"
        assert session.no_push and session.verification_command is None and session.base_branch == "production"
        assert task_snapshot(session)["checkout"] == CONFIG_SLUG
        assert task_snapshot(session)["checkout_kind"] == "deployment_configuration"


async def test_no_configuration_link_means_no_checkout(database, fleet_settings, monkeypatch):
    ingest_team(monkeypatch, 3)
    await three_batches(database)
    own, without, host = await queued_sessions(database)
    assert task_snapshot(own)["checkout_kind"] == "image_source"
    for session in (without, host):
        assert (session.repo_url, session.team_repository_id) == (None, None)
        assert (task_snapshot(session)["checkout"], task_snapshot(session)["checkout_kind"]) == (None, None)


async def test_the_configuration_repository_is_not_evidence(database, fleet_settings, monkeypatch):
    ingest_team(monkeypatch, 3)
    await three_batches(database)
    without_link = {row.id: row.evidence_fingerprint for row in (await assessments(database)).values()}
    async with database.begin() as conn:
        await link_repository(conn)
    await security_fleet.sync_assessments()
    await queued_sessions(database)
    claimed = await assessments(database)
    assert {row.id: row.claimed_fingerprint for row in claimed.values()} == without_link
    assert {row.id: row.evidence_fingerprint for row in claimed.values()} == without_link
