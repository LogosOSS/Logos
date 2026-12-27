"""Fleet inventory intake, assessment pairs and retention; the schema is owned by the webservice's Liquibase."""

from __future__ import annotations

import asyncio
import hashlib
import json
import re
from datetime import datetime, timedelta
from typing import Any, Literal

from fastapi.responses import JSONResponse
from sqlalchemy import text

from . import db, security_fleet_notes
from .config import SEVERITY_NAMES, settings
from .security_fleet_models import AnswerInput, FleetHost, InventoryInput, OverrideInput


class StaleSnapshot(Exception):
    """The snapshot is older than the source's last accepted one."""


BODY_LIMITS = {
    "/security/inventory": 8 * 1024 * 1024,
    "/security/scans/trivy": 64 * 1024 * 1024,
}


class BodyLimitMiddleware:
    """Reject oversized or undeclared POST bodies of the intake routes before anything reads them."""

    def __init__(self, app) -> None:
        self.app = app

    async def __call__(self, scope, receive, send) -> None:
        limit = BODY_LIMITS.get(scope.get("path")) if scope["type"] == "http" and scope["method"] == "POST" else None
        if limit is None:
            await self.app(scope, receive, send)
            return
        declared = dict(scope["headers"]).get(b"content-length")
        if declared is None or not (declared.isascii() and declared.isdigit()):
            status, detail = 411, "A valid Content-Length is required"
        elif int(declared) > limit:
            status, detail = 413, f"Request body exceeds {limit} bytes"
        else:
            await self.app(scope, receive, send)
            return
        await JSONResponse({"detail": detail}, status_code=status)(scope, receive, send)


def _facts(host: FleetHost) -> dict[str, Any]:
    facts = {
        "os": host.os.model_dump() if host.os else None,
        "kernel": host.kernel,
        "packages": host.packages,
        "docker": host.docker.model_dump() if host.docker else None,
    }
    # Present only when reported, so hosts of a source without firewall facts stay unchanged.
    if host.firewall is not None:
        facts["firewall"] = host.firewall.model_dump()
    return facts


def _json_or_null(value: Any) -> str | None:
    """JSON text, or None for SQL NULL: an unreported value must not become a JSON null."""
    return None if value is None else json.dumps(value)


def _by_name(row: dict) -> str:
    return row["name"]


def _container_rows(host: FleetHost) -> list[dict[str, Any]]:
    return sorted(
        (
            {
                "name": c.name,
                "image_id": c.image_id,
                "image_ref": c.image_ref,
                "repo_digests": c.repo_digests,
                "compose_project": c.compose_project,
                "compose_service": c.compose_service,
                "published_ports": (None if c.published_ports is None else [p.model_dump() for p in c.published_ports]),
                "networks": c.networks,
            }
            for c in host.containers
        ),
        key=_by_name,
    )


async def ingest_inventory(body: InventoryInput, by: str) -> dict:
    """Apply one snapshot in one transaction; `by` is the authorised caller for audit logging."""
    async with db.sessionmaker()() as conn:
        await conn.execute(
            text("INSERT INTO security_fleet_sources (source) VALUES (:source) ON CONFLICT DO NOTHING"),
            {"source": body.source},
        )
        last = (
            await conn.execute(
                text("SELECT last_observed_at FROM security_fleet_sources WHERE source = :source FOR UPDATE"),
                {"source": body.source},
            )
        ).scalar_one()
        if last is not None:
            if body.observed_at < last:
                await conn.rollback()
                raise StaleSnapshot("Snapshot is older than the last accepted one")
            if body.observed_at == last:
                await conn.rollback()
                return {"added": 0, "updated": 0, "removed": 0, "unchanged": True}

        keys = [host.key for host in body.hosts]
        # Locked in key order before the containers are read: a cleanup that holds one of these
        # hosts finishes first, and a host it deleted is then absent here and written anew with
        # its containers instead of being compared with containers that no longer exist.
        existing = {
            row["key"]: row
            for row in (
                await conn.execute(
                    text("""SELECT key, source, kind, display_name, groups, inventory_ref, coverage, coverage_reason,
                                   facts, removed_at FROM security_fleet_hosts WHERE key = ANY(:keys)
                            ORDER BY key FOR UPDATE"""),
                    {"keys": keys},
                )
            )
            .mappings()
            .all()
        }
        stored_containers: dict[str, list[dict]] = {}
        for row in (
            (
                await conn.execute(
                    text("""SELECT host_key, name, image_id, image_ref, repo_digests, compose_project, compose_service,
                                   published_ports, networks
                            FROM security_fleet_containers WHERE host_key = ANY(:keys)"""),
                    {"keys": keys},
                )
            )
            .mappings()
            .all()
        ):
            stored_containers.setdefault(row["host_key"], []).append({k: v for k, v in row.items() if k != "host_key"})

        for rows in stored_containers.values():
            rows.sort(key=_by_name)

        added = updated = 0
        for host in body.hosts:
            values = {
                "key": host.key,
                "source": body.source,
                "kind": host.kind,
                "display_name": host.display_name,
                "groups": json.dumps(host.groups),
                "inventory_ref": host.inventory_ref,
                "coverage": host.coverage,
                "coverage_reason": host.coverage_reason,
                "facts": json.dumps(_facts(host)),
                "observed_at": body.observed_at,
            }
            old = existing.get(host.key)
            containers = _container_rows(host)
            if old is None:
                added += 1
                changed = True
            else:
                changed = (
                    old["removed_at"] is not None
                    or old["source"] != body.source
                    or old["kind"] != host.kind
                    or old["display_name"] != host.display_name
                    or old["groups"] != host.groups
                    or old["inventory_ref"] != host.inventory_ref
                    or old["coverage"] != host.coverage
                    or old["coverage_reason"] != host.coverage_reason
                    or old["facts"] != json.loads(values["facts"])
                    or stored_containers.get(host.key, []) != containers
                )
                updated += changed
            await conn.execute(
                text("""INSERT INTO security_fleet_hosts (key, source, kind, display_name, groups, inventory_ref,
                            coverage, coverage_reason, facts, observed_at, removed_at, updated_at)
                        VALUES (:key, :source, :kind, :display_name, CAST(:groups AS jsonb), :inventory_ref,
                            :coverage, :coverage_reason, CAST(:facts AS jsonb), :observed_at, NULL, now())
                        ON CONFLICT (key) DO UPDATE SET source = EXCLUDED.source, kind = EXCLUDED.kind,
                            display_name = EXCLUDED.display_name, groups = EXCLUDED.groups,
                            inventory_ref = EXCLUDED.inventory_ref, coverage = EXCLUDED.coverage,
                            coverage_reason = EXCLUDED.coverage_reason, facts = EXCLUDED.facts,
                            observed_at = EXCLUDED.observed_at, removed_at = NULL,
                            updated_at = CASE WHEN :changed THEN now() ELSE security_fleet_hosts.updated_at END"""),
                {**values, "changed": changed},
            )
            if old is not None and stored_containers.get(host.key, []) == containers:
                continue
            await conn.execute(text("DELETE FROM security_fleet_containers WHERE host_key = :key"), {"key": host.key})
            if containers:
                await conn.execute(
                    text("""INSERT INTO security_fleet_containers (host_key, name, image_id, image_ref, repo_digests,
                                compose_project, compose_service, published_ports, networks)
                            VALUES (:host_key, :name, :image_id, :image_ref, CAST(:repo_digests AS jsonb),
                                :compose_project, :compose_service, CAST(:published_ports AS jsonb),
                                CAST(:networks AS jsonb))"""),
                    [
                        {
                            **c,
                            "host_key": host.key,
                            "repo_digests": json.dumps(c["repo_digests"]),
                            "published_ports": _json_or_null(c["published_ports"]),
                            "networks": _json_or_null(c["networks"]),
                        }
                        for c in containers
                    ],
                )

        removed = 0
        if body.complete:
            removed = (
                await conn.execute(
                    text("""UPDATE security_fleet_hosts SET removed_at = now(), updated_at = now()
                            WHERE source = :source AND removed_at IS NULL AND NOT (key = ANY(:keys))"""),
                    {"source": body.source, "keys": keys},
                )
            ).rowcount

        if body.images:
            await conn.execute(
                text(
                    """INSERT INTO security_fleet_images (image_id, repositories, scan, gap_reason, scanned_at)
                        VALUES (:image_id, CAST(:repositories AS jsonb), :scan, :gap_reason, :scanned_at)
                        ON CONFLICT (image_id) DO UPDATE SET repositories = EXCLUDED.repositories,
                            scan = EXCLUDED.scan, gap_reason = EXCLUDED.gap_reason, scanned_at = EXCLUDED.scanned_at"""
                ),
                [{**i.model_dump(), "repositories": json.dumps(i.repositories)} for i in body.images],
            )
        used = sorted({c.image_id for host in body.hosts for c in host.containers})
        if used:
            # An image a carried container runs but the snapshot does not list still gets a row,
            # so its last use is recorded; it counts as a gap until it is listed as scanned.
            await conn.execute(
                text("""INSERT INTO security_fleet_images (image_id, scan, last_used_at)
                        SELECT image_id, 'gap', :at FROM unnest(CAST(:ids AS text[])) AS image_id
                        ON CONFLICT (image_id) DO UPDATE SET last_used_at =
                            GREATEST(security_fleet_images.last_used_at, EXCLUDED.last_used_at)"""),
                {"ids": used, "at": body.observed_at},
            )

        await conn.execute(
            text("""UPDATE security_fleet_sources SET last_observed_at = :at,
                        last_complete_at = CASE WHEN :complete THEN :at ELSE last_complete_at END
                    WHERE source = :source"""),
            {"at": body.observed_at, "complete": body.complete, "source": body.source},
        )
        await conn.commit()
    return {"added": added, "updated": updated, "removed": removed, "unchanged": False}


async def store_findings(
    subject_kind: Literal["image", "host"],
    subject_key: str,
    scanned_at: datetime,
    results: list[dict],
    by: str,
    repository_id: int | None = None,
    stale_ok: bool = False,
) -> dict:
    """Replace the subject's finding set with a full report.

    `results` are Trivy `Results` dicts keyed by their Trivy names. The staleness marker is
    `security_fleet_images.findings_scanned_at` for images and `security_fleet_host_scans` for
    hosts, so an empty report is still recorded. `by` is the authorised caller. With `stale_ok`
    an older report is skipped as unchanged instead of raising.
    """
    rows: dict[tuple, dict[str, Any]] = {}
    advisories: dict[str, tuple[str, str]] = {}
    for result in results:
        target = result.get("Target") or ""
        for item in result.get("Vulnerabilities") or []:
            advisory_id = item["VulnerabilityID"]
            # Rows colliding on the unique key within one report are merged; the last one wins.
            rows[(advisory_id, item["PkgName"], item["InstalledVersion"], target)] = {
                "kind": subject_kind,
                "key": subject_key,
                "advisory": advisory_id,
                "package": item["PkgName"],
                "installed": item["InstalledVersion"],
                "fixed": item.get("FixedVersion") or None,
                "severity": item["Severity"],
                "target": target,
                "at": scanned_at,
            }
            title, description = item.get("Title") or "", item.get("Description") or ""
            if title or description:
                advisories[advisory_id] = (title, description)

    async with db.sessionmaker()() as conn:
        if subject_kind == "image":
            await conn.execute(
                text("""INSERT INTO security_fleet_images (image_id, scan, scanned_at)
                        VALUES (:key, 'scanned', :at) ON CONFLICT (image_id) DO NOTHING"""),
                {"key": subject_key, "at": scanned_at},
            )
            last = (
                await conn.execute(
                    text("SELECT findings_scanned_at FROM security_fleet_images WHERE image_id = :key FOR UPDATE"),
                    {"key": subject_key},
                )
            ).scalar_one()
        else:
            await conn.execute(
                text("INSERT INTO security_fleet_host_scans (host_key) VALUES (:key) ON CONFLICT DO NOTHING"),
                {"key": subject_key},
            )
            last = (
                await conn.execute(
                    text("SELECT scanned_at FROM security_fleet_host_scans WHERE host_key = :key FOR UPDATE"),
                    {"key": subject_key},
                )
            ).scalar_one()
        if last is not None and scanned_at < last:
            await conn.rollback()
            if stale_ok:
                return {"stored": 0, "unchanged": True}
            raise StaleSnapshot("Scan is older than the last accepted one")
        if last is not None and scanned_at == last:
            if subject_kind == "image" and repository_id is not None:
                await conn.execute(
                    text("UPDATE security_fleet_images SET repository_id = :repo WHERE image_id = :key"),
                    {"repo": repository_id, "key": subject_key},
                )
            await conn.commit()
            return {"stored": 0, "unchanged": True}

        await conn.execute(
            text("DELETE FROM security_fleet_findings WHERE subject_kind = :kind AND subject_key = :key"),
            {"kind": subject_kind, "key": subject_key},
        )
        if rows:
            await conn.execute(
                text("""INSERT INTO security_fleet_findings (subject_kind, subject_key, advisory_id, package,
                            installed_version, fixed_version, severity, target, scanned_at)
                        VALUES (:kind, :key, :advisory, :package, :installed, :fixed, :severity, :target, :at)"""),
                list(rows.values()),
            )
        if advisories:
            await conn.execute(
                text("""INSERT INTO security_fleet_advisories (advisory_id, title, description)
                        VALUES (:id, :title, :description)
                        ON CONFLICT (advisory_id) DO UPDATE SET title = EXCLUDED.title,
                            description = EXCLUDED.description, updated_at = now()"""),
                [{"id": k, "title": t, "description": d} for k, (t, d) in advisories.items()],
            )
        if subject_kind == "image":
            await conn.execute(
                text("""UPDATE security_fleet_images SET findings_scanned_at = :at,
                            repository_id = COALESCE(:repo, repository_id) WHERE image_id = :key"""),
                {"at": scanned_at, "repo": repository_id, "key": subject_key},
            )
        else:
            await conn.execute(
                text("UPDATE security_fleet_host_scans SET scanned_at = :at WHERE host_key = :key"),
                {"at": scanned_at, "key": subject_key},
            )
        await conn.commit()
    return {"stored": len(rows), "unchanged": False}


# --- assessment pairs ---------------------------------------------------------

SEVERITIES = SEVERITY_NAMES
RATINGS = ("urgent", "unconfirmed", "relevant", "low", "not_relevant")
ARMED = frozenset({"urgent", "unconfirmed"})
AGENT = "LogosOSSAgent"
TRIGGER_KIND = "security-fleet"
FLEET_PRIORITY = (75, "Fleet security assessment")
CRITICAL_PRIORITY = (90, "Critical fleet security assessment")
HOST_RETENTION = timedelta(days=30)
IMAGE_RETENTION = timedelta(days=30)
ASSESSMENT_RETENTION = timedelta(days=90)

PairKey = tuple[str, str, str]

# A finding is present while its image runs in a container of a non-removed host, or while its
# host is not removed. `pairs` ranks each (advisory, package, installed version) by the highest
# severity among its present findings: 1 = UNKNOWN … 5 = CRITICAL.
PRESENT_CTE = """
    live_images AS (
        SELECT DISTINCT c.image_id FROM security_fleet_containers c
        JOIN security_fleet_hosts h ON h.key = c.host_key
        WHERE h.removed_at IS NULL
    ),
    present AS (
        SELECT f.* FROM security_fleet_findings f
        JOIN live_images l ON f.subject_kind = 'image' AND f.subject_key = l.image_id
        UNION ALL
        SELECT f.* FROM security_fleet_findings f
        JOIN security_fleet_hosts h ON f.subject_kind = 'host' AND f.subject_key = h.key AND h.removed_at IS NULL
    ),
    pairs AS (
        SELECT advisory_id, package, installed_version,
               max(array_position(ARRAY['UNKNOWN', 'LOW', 'MEDIUM', 'HIGH', 'CRITICAL'], severity)) AS rank
        FROM present GROUP BY advisory_id, package, installed_version
    )"""

# Present pairs that are assessed (CRITICAL, a configured severity, or a known-exploited
# advisory) or that already have an assessment row. Needs the `assess_ranks` parameter.
TRACKED_CTE = """
    tracked AS (
        SELECT p.advisory_id, p.package, p.installed_version, p.rank,
               COALESCE(i.known_exploited, false) AS known_exploited,
               (COALESCE(i.known_exploited, false) OR p.rank = ANY(:assess_ranks)) AS assessed,
               a.id, a.status, a.rating, a.override, a.report, a.answers, a.session_id, a.created_at,
               a.updated_at, a.rated_fingerprint, a.evidence_fingerprint
        FROM pairs p
        LEFT JOIN security_incidents i ON i.advisory_id = p.advisory_id
        LEFT JOIN security_fleet_assessments a ON a.advisory_id = p.advisory_id AND a.package = p.package
            AND a.installed_version = p.installed_version
        WHERE a.id IS NOT NULL OR COALESCE(i.known_exploited, false) OR p.rank = ANY(:assess_ranks)
    )"""

WANTED = """unnest(CAST(:advisories AS text[]), CAST(:packages AS text[]), CAST(:versions AS text[]))
            AS w(advisory_id, package, installed_version)"""


def assess_ranks() -> list[int]:
    """Severity ranks the model rates: CRITICAL always, plus the configured severities."""
    names = {"CRITICAL", *settings.fleet_assess_severities}
    return sorted(SEVERITIES.index(s) + 1 for s in names if s in SEVERITIES)


def wanted(keys: list[PairKey]) -> dict[str, list[str]]:
    return {
        "advisories": [k[0] for k in keys],
        "packages": [k[1] for k in keys],
        "versions": [k[2] for k in keys],
    }


def pair_key(row) -> PairKey:
    return (row["advisory_id"], row["package"], row["installed_version"])


def is_critical(evidence: dict) -> bool:
    return any(f["severity"] == "CRITICAL" for subject in evidence["subjects"] for f in subject["findings"])


async def _sync_waiting_priorities(conn, rows, evidence: dict[PairKey, dict]) -> None:
    """Keep automatic priorities current even when the waiting queue is full."""
    sessions, critical = set(), set()
    for row in rows:
        if row["status"] == "analyzing" and row["session_id"] is not None:
            sessions.add(row["session_id"])
            if is_critical(evidence[pair_key(row)]):
                critical.add(row["session_id"])
    # Older sessions may contain both severities. Leave operator moves and started sessions alone.
    for ids, previous, target in (
        (critical, FLEET_PRIORITY, CRITICAL_PRIORITY),
        (sessions - critical, CRITICAL_PRIORITY, FLEET_PRIORITY),
    ):
        if not ids:
            continue
        await conn.execute(
            text("""UPDATE agent_sessions SET priority = :priority, priority_reason = :reason
                    WHERE id = ANY(:ids) AND trigger_kind = :kind AND status = 'queued'
                      AND priority = :previous_priority AND priority_reason = :previous_reason"""),
            {
                "ids": sorted(ids),
                "kind": TRIGGER_KIND,
                "priority": target[0],
                "reason": target[1],
                "previous_priority": previous[0],
                "previous_reason": previous[1],
            },
        )


def effective_rating(rating: str | None, override: dict | None, severity: str, known_exploited: bool) -> str | None:
    """Admin override, else model rating, else `unconfirmed` for unrated CRITICAL or KEV pairs."""
    if override:
        return override["rating"]
    if rating:
        return rating
    if severity == "CRITICAL" or known_exploited:
        return "unconfirmed"
    return None


def classify_host(
    coverage: str, fully_scanned: bool, ratings: list[str | None]
) -> Literal["critical", "relevant", "unknown", "clean"]:
    if any(rating in ARMED for rating in ratings):
        return "critical"
    if coverage != "ok" or not fully_scanned:
        return "unknown"
    if "relevant" in ratings:
        return "relevant"
    return "clean"


def _canonical_json(value: Any) -> str:
    return json.dumps(value, sort_keys=True, separators=(",", ":"))


def _canonical(value: Any, key: str | None = None) -> Any:
    """The value with every list sorted by its items' canonical JSON, except firewall rules.

    A firewall applies the first rule that matches, so swapping two overlapping rules can open a
    port: the order of `firewall.rules` is evidence and is kept.
    """
    if isinstance(value, dict):
        return {
            k: (
                [_canonical(rule) for rule in v]
                if key == "firewall" and k == "rules" and isinstance(v, list)
                else _canonical(v, k)
            )
            for k, v in value.items()
        }
    if isinstance(value, list):
        return sorted((_canonical(v) for v in value), key=_canonical_json)
    return value


def _raw_fingerprint(evidence: dict) -> str:
    """SHA-256 of the canonical JSON of the evidence; the order of list items does not count, except
    for firewall rules.

    The advisory description is left out: Trivy database updates reword it often, and a new
    wording alone must not queue every pair again or clear its override. The session task
    still carries it.
    """
    advisory = evidence.get("advisory") or {}
    hashed = {**evidence, "advisory": {"title": advisory.get("title")}}
    return hashlib.sha256(_canonical_json(_canonical(hashed)).encode()).hexdigest()


def _image_finding(image_id: str, finding: dict) -> dict:
    # Trivy labels the same OS packages with either the registry manifest reference
    # or the CycloneDX filename. The subject already identifies the immutable image.
    # Keep the distribution and every package/file target, including unfamiliar formats.
    source, separator, distro = finding["target"].partition(" (")
    if (
        separator
        and distro.endswith(")")
        and len(distro) > 1
        and (
            re.fullmatch(r"[a-z0-9][a-z0-9._:/-]*@sha256:[a-f0-9]{64}", source)
            or source.rsplit("/", 1)[-1] == f"{image_id}.cdx.json"
        )
    ):
        return {**finding, "target": {"image_os": distro[:-1]}}
    return finding


def evidence_fingerprint(evidence: dict) -> str:
    """Compare image OS findings independently of the scan input, keeping the raw target in the task."""
    subjects = []
    for subject in evidence.get("subjects", []):
        if subject.get("kind") == "image" and subject.get("findings"):
            findings = [_image_finding(subject["key"], finding) for finding in subject["findings"]]
            subject = {**subject, "findings": findings}
        subjects.append(subject)
    return _raw_fingerprint({**evidence, "subjects": subjects} if subjects else evidence)


async def tracked_pairs(conn) -> list:
    return (
        (
            await conn.execute(
                text(f"""WITH {PRESENT_CTE}, {TRACKED_CTE}
                         SELECT advisory_id, package, installed_version, id FROM tracked"""),
                {"assess_ranks": assess_ranks()},
            )
        )
        .mappings()
        .all()
    )


def _answers(stored: list | None) -> list[dict]:
    items = [
        {"question": a.get("question"), "answer": a.get("answer"), "hosts": sorted(a.get("hosts") or [])}
        for a in stored or []
    ]
    return sorted(items, key=_canonical_json)


def _host_evidence(row) -> dict:
    host = {
        "key": row["key"],
        "kind": row["kind"],
        "groups": row["groups"],
        "os": {"id": row["os_id"], "version_id": row["os_version_id"]},
        "kernel": row["kernel"],
        "containers": [],
    }
    # Exposure keys appear only when reported, so evidence without them keeps its fingerprint.
    if row["firewall"] is not None:
        host["firewall"] = row["firewall"]
    return host


HOST_EVIDENCE_COLUMNS = """h.key, h.kind, h.groups, h.facts->'os'->>'id' AS os_id,
    h.facts->'os'->>'version_id' AS os_version_id, h.facts->>'kernel' AS kernel, h.facts->'firewall' AS firewall"""

# Networks whose members are not peers: the host's own network stack, and no network at all.
UNSHARED_NETWORKS = ("host", "none")
MAX_PEERS = 20


def _network_evidence(
    host: str, container: str, network: str, members: dict[tuple[str, str], list[str]], unknown: dict[str, int]
) -> dict:
    """A network of a container, with the other containers of its host on it (at most `MAX_PEERS`).

    `unknown_peers` counts the host's containers whose networks were not reported: any of them may
    be on this network, so the peer list is incomplete whenever it is present.
    """
    entry: dict[str, Any] = {"name": network}
    if network in UNSHARED_NETWORKS:
        return entry
    peers = [name for name in members.get((host, network), []) if name != container]
    entry["peers"] = peers[:MAX_PEERS]
    if len(peers) > MAX_PEERS:
        entry["more_peers"] = len(peers) - MAX_PEERS
    if unknown.get(host):
        entry["unknown_peers"] = unknown[host]
    return entry


def _container_evidence(row, members: dict[tuple[str, str], list[str]], unknown: dict[str, int]) -> dict:
    container = {
        "name": row["name"],
        "image_ref": row["image_ref"],
        "compose_project": row["compose_project"],
        "compose_service": row["compose_service"],
    }
    if row["published_ports"] is not None:
        container["published_ports"] = row["published_ports"]
    if row["networks"] is not None:
        container["networks"] = [
            _network_evidence(row["key"], row["name"], network, members, unknown) for network in row["networks"]
        ]
    return container


# The runner's capacity snapshot shares this event loop. Let it run during large fleet scans.
async def _cooperative_rows(rows):
    for index, row in enumerate(rows):
        if index and index % 128 == 0:
            await asyncio.sleep(0)
        yield row


async def batch_evidence(conn, answers: dict[PairKey, list]) -> dict[PairKey, dict]:
    """Evidence of each pair from its present findings; coverage and timestamps are left out."""
    keys = list(answers)
    if not keys:
        return {}
    findings = (
        (
            await conn.execute(
                text(f"""WITH {PRESENT_CTE}
                        SELECT p.subject_kind, p.subject_key, p.advisory_id, p.package, p.installed_version,
                               p.target, p.fixed_version, p.severity
                        FROM present p JOIN {WANTED} ON w.advisory_id = p.advisory_id AND w.package = p.package
                            AND w.installed_version = p.installed_version"""),
                wanted(keys),
            )
        )
        .mappings()
        .all()
    )
    images = sorted({f["subject_key"] for f in findings if f["subject_kind"] == "image"})
    hosts = sorted({f["subject_key"] for f in findings if f["subject_kind"] == "host"})
    advisories = sorted({k[0] for k in keys})

    container_rows = (
        (
            await conn.execute(
                text(f"""SELECT c.image_id, c.name, c.image_ref, c.compose_project, c.compose_service,
                                c.published_ports, c.networks, {HOST_EVIDENCE_COLUMNS}
                         FROM security_fleet_containers c
                         JOIN security_fleet_hosts h ON h.key = c.host_key AND h.removed_at IS NULL
                         WHERE c.image_id = ANY(:images)"""),
                {"images": images},
            )
        )
        .mappings()
        .all()
    )
    members: dict[tuple[str, str], list[str]] = {}
    unknown: dict[str, int] = {}
    for row in await conn.execute(
        text("""SELECT host_key, name, networks FROM security_fleet_containers
                WHERE host_key = ANY(:hosts) ORDER BY host_key, name"""),
        {"hosts": sorted({row["key"] for row in container_rows if row["networks"]})},
    ):
        if row.networks is None:
            unknown[row.host_key] = unknown.get(row.host_key, 0) + 1
        for network in row.networks or ():
            members.setdefault((row.host_key, network), []).append(row.name)
    image_hosts: dict[str, dict[str, dict]] = {}
    for row in container_rows:
        entry = image_hosts.setdefault(row["image_id"], {}).setdefault(row["key"], _host_evidence(row))
        entry["containers"].append(_container_evidence(row, members, unknown))
    host_facts = {
        row["key"]: _host_evidence(row)
        for row in (
            await conn.execute(
                text(f"SELECT {HOST_EVIDENCE_COLUMNS} FROM security_fleet_hosts h WHERE h.key = ANY(:hosts)"),
                {"hosts": hosts},
            )
        )
        .mappings()
        .all()
    }
    kev = set(
        (
            await conn.execute(
                text("SELECT advisory_id FROM security_incidents WHERE known_exploited AND advisory_id = ANY(:ids)"),
                {"ids": advisories},
            )
        )
        .scalars()
        .all()
    )
    texts = {
        row["advisory_id"]: {"title": row["title"], "description": row["description"]}
        for row in (
            await conn.execute(
                text("""SELECT advisory_id, title, description FROM security_fleet_advisories
                        WHERE advisory_id = ANY(:ids)"""),
                {"ids": advisories},
            )
        )
        .mappings()
        .all()
    }

    subjects: dict[PairKey, dict[tuple[str, str], dict]] = {key: {} for key in keys}
    async for f in _cooperative_rows(findings):
        kind, subject_key = f["subject_kind"], f["subject_key"]
        subject = subjects[pair_key(f)].get((kind, subject_key))
        if subject is None:
            if kind == "image":
                running = image_hosts.get(subject_key, {}).values()
            else:
                running = [host_facts[subject_key]] if subject_key in host_facts else []
            subject = subjects[pair_key(f)][(kind, subject_key)] = {
                "kind": kind,
                "key": subject_key,
                "findings": [],
                "hosts": sorted(
                    ({**h, "containers": sorted(h["containers"], key=_canonical_json)} for h in running),
                    key=lambda h: h["key"],
                ),
            }
        subject["findings"].append(
            {"target": f["target"], "fixed_version": f["fixed_version"], "severity": f["severity"]}
        )

    matcher = security_fleet_notes.Matcher(await security_fleet_notes.stored(conn))
    evidence = {}
    async for key in _cooperative_rows(keys):
        listed = sorted(subjects[key].values(), key=lambda s: (s["kind"], s["key"]))
        for subject in listed:
            subject["findings"].sort(key=_canonical_json)
        evidence[key] = {
            "advisory_id": key[0],
            "package": key[1],
            "installed_version": key[2],
            "known_exploited": key[0] in kev,
            "advisory": texts.get(key[0], {"title": None, "description": None}),
            "subjects": listed,
            "answers": _answers(answers.get(key)),
        }
        # Present only when a note matches, so a pair without notes keeps its fingerprint.
        matched = matcher.for_subjects(listed)
        if matched:
            evidence[key]["notes"] = matched
    return evidence


async def pair_evidence(conn, advisory_id: str, package: str, installed_version: str) -> dict:
    """The evidence a pair is fingerprinted and rated on: its present subjects and admin answers."""
    key = (advisory_id, package, installed_version)
    stored = (
        await conn.execute(
            text("""SELECT answers FROM security_fleet_assessments
                    WHERE advisory_id = :a AND package = :p AND installed_version = :v"""),
            {"a": advisory_id, "p": package, "v": installed_version},
        )
    ).scalar_one_or_none()
    return (await batch_evidence(conn, {key: stored or []}))[key]


async def record_events(conn, rows: list[dict]) -> None:
    if rows:
        await conn.execute(
            text("""INSERT INTO security_fleet_assessment_events (assessment_id, status, detail, created_by, created_at)
                    VALUES (:id, :status, CAST(:detail AS jsonb), :by, COALESCE(:at, now()))"""),
            [{"by": AGENT, "at": None, **row, "detail": json.dumps(row.get("detail", {}))} for row in rows],
        )


async def sync_assessments() -> int:
    """Create rows for new assessed pairs and track evidence changes; returns the rows (re)queued.

    A changed fingerprint clears the pair's override (with an `override_cleared` event) and queues
    the pair again. A pair a session is analysing keeps its status: the session stores the
    fingerprint it was claimed with as `rated_fingerprint`, so the next sync sees the difference and
    queues the pair again. Pairs without a present finding are left to `cleanup`.
    """
    async with db.sessionmaker()() as conn:
        tracked = await tracked_pairs(conn)
        missing = [pair_key(row) for row in tracked if row["id"] is None]
        if missing:
            await conn.execute(
                text("""INSERT INTO security_fleet_assessments (advisory_id, package, installed_version)
                        VALUES (:a, :p, :v) ON CONFLICT DO NOTHING"""),
                [{"a": a, "p": p, "v": v} for a, p, v in missing],
            )
        keys = [pair_key(row) for row in tracked]
        rows = (
            (
                await conn.execute(
                    text(f"""SELECT a.id, a.advisory_id, a.package, a.installed_version, a.status, a.override,
                                   a.answers, a.evidence_fingerprint, a.rated_fingerprint, a.session_id
                            FROM security_fleet_assessments a JOIN {WANTED}
                                ON w.advisory_id = a.advisory_id AND w.package = a.package
                                AND w.installed_version = a.installed_version
                            ORDER BY a.id FOR UPDATE OF a"""),
                    wanted(keys),
                )
            )
            .mappings()
            .all()
        )
        evidence = await batch_evidence(conn, {pair_key(r): r["answers"] for r in rows})
        moved, requeued, outdated, cleared, upgrades = [], [], [], [], []
        async for row in _cooperative_rows(rows):
            current = evidence[pair_key(row)]
            fingerprint = evidence_fingerprint(current)
            previous = row["evidence_fingerprint"]
            if previous and fingerprint != previous and _raw_fingerprint(current) == previous:
                # Upgrade only hashes proven to describe this exact snapshot. In particular,
                # never promote a superseded rating or claim to the current evidence.
                upgrades.append({"id": row["id"], "fp": fingerprint})
            elif fingerprint != previous:
                # A batch reads live evidence under its claim lock. It may have already
                # rated a newer scan than the previous sync saw.
                if row["status"] == "analyzing" or (
                    row["status"] == "rated" and row["rated_fingerprint"] == fingerprint
                ):
                    moved.append({"id": row["id"], "fp": fingerprint})
                else:
                    requeued.append({"id": row["id"], "fp": fingerprint})
                if row["override"] is not None:
                    cleared.append(
                        {"id": row["id"], "status": "override_cleared", "detail": {"override": row["override"]}}
                    )
                continue
            if row["status"] == "rated" and row["rated_fingerprint"] not in (previous, fingerprint):
                # The evidence changed while a session rated the pair: rate it again, and keep an
                # override set since that change.
                outdated.append({"id": row["id"]})
        if upgrades:
            await conn.execute(
                text("""UPDATE security_fleet_assessments SET evidence_fingerprint = :fp,
                        rated_fingerprint = CASE WHEN rated_fingerprint = evidence_fingerprint
                            THEN :fp ELSE rated_fingerprint END,
                        claimed_fingerprint = CASE WHEN claimed_fingerprint = evidence_fingerprint
                            THEN :fp ELSE claimed_fingerprint END WHERE id = :id"""),
                upgrades,
            )
        if moved:
            await conn.execute(
                text("""UPDATE security_fleet_assessments SET evidence_fingerprint = :fp, override = NULL,
                            updated_at = now() WHERE id = :id"""),
                moved,
            )
        if requeued:
            await conn.execute(
                text("""UPDATE security_fleet_assessments SET evidence_fingerprint = :fp, status = 'queued',
                            override = NULL, updated_at = now() WHERE id = :id"""),
                requeued,
            )
        if outdated:
            await conn.execute(
                text("UPDATE security_fleet_assessments SET status = 'queued', updated_at = now() WHERE id = :id"),
                outdated,
            )
        await record_events(conn, cleared)
        await _sync_waiting_priorities(conn, rows, evidence)
        await conn.commit()
    return len(requeued) + len(outdated)


# --- admin answers and overrides --------------------------------------------------


async def _locked(conn, assessment_id: int):
    return (
        (
            await conn.execute(
                text("""SELECT id, report FROM security_fleet_assessments WHERE id = :id FOR UPDATE"""),
                {"id": assessment_id},
            )
        )
        .mappings()
        .first()
    )


async def answer(assessment_id: int, body: AnswerInput, by: str) -> bool:
    """Store an admin's answer to a current question as evidence, and queue the pair for a new rating.

    Raises ValueError when the question is not one the current rating asks. The status and session of an
    analysing pair stay untouched; `sync_assessments` applies the new evidence as it does for any change.
    """
    async with db.sessionmaker()() as conn:
        row = await _locked(conn, assessment_id)
        if row is None:
            return False
        # An answer keeps the hosts its question covered: when more hosts run the image later, it is
        # still evidence for those hosts only.
        questions = {q["question"].strip(): q for q in ((row["report"] or {}).get("questions") or [])}
        question = body.question.strip()
        if question not in questions:
            raise ValueError("Answer one of the current questions")
        entry = {
            "question": question,
            "hosts": sorted(questions[question].get("hosts") or []),
            "answer": body.answer.strip(),
            "by": by,
            "at": datetime.now().astimezone(),
        }
        await conn.execute(
            text("""UPDATE security_fleet_assessments SET answers = answers || CAST(:entry AS jsonb),
                        updated_at = now() WHERE id = :id"""),
            {"id": assessment_id, "entry": json.dumps([{**entry, "at": entry["at"].isoformat()}])},
        )
        await record_events(
            conn,
            [
                {
                    "id": assessment_id,
                    "status": "answered",
                    "by": by,
                    "detail": {"question": question, "answer": entry["answer"]},
                }
            ],
        )
        await conn.commit()
    # Set-based and cheap: the same fingerprint, queue and override rules as for any evidence change.
    await sync_assessments()
    return True


async def set_override(assessment_id: int, body: OverrideInput, by: str) -> bool:
    """Store an admin override on the pair's current evidence.

    The fingerprint is refreshed first, with the queue rule of `sync_assessments`, so that a sync
    after the override sees no evidence change and keeps it. A change that comes later clears it.
    """
    async with db.sessionmaker()() as conn:
        row = (
            (
                await conn.execute(
                    text("""SELECT id, advisory_id, package, installed_version, status, evidence_fingerprint
                            FROM security_fleet_assessments WHERE id = :id FOR UPDATE"""),
                    {"id": assessment_id},
                )
            )
            .mappings()
            .first()
        )
        if row is None:
            return False
        fingerprint, requeue = row["evidence_fingerprint"], False
        evidence = await pair_evidence(conn, row["advisory_id"], row["package"], row["installed_version"])
        if evidence["subjects"] and _raw_fingerprint(evidence) != fingerprint:
            fingerprint = evidence_fingerprint(evidence)
            requeue = fingerprint != row["evidence_fingerprint"] and row["status"] != "analyzing"
        override = {
            "rating": body.rating,
            "reason": body.reason.strip(),
            "by": by,
            "at": datetime.now().astimezone().isoformat(),
        }
        await conn.execute(
            text("""UPDATE security_fleet_assessments SET override = CAST(:override AS jsonb),
                        evidence_fingerprint = :fp, status = CASE WHEN :requeue THEN 'queued' ELSE status END,
                        updated_at = now()
                    WHERE id = :id"""),
            {"id": assessment_id, "override": json.dumps(override), "fp": fingerprint, "requeue": requeue},
        )
        await record_events(conn, [{"id": assessment_id, "status": "override", "by": by, "detail": override}])
        await conn.commit()
    return True


async def clear_override(assessment_id: int, by: str) -> bool:
    """Remove the override; raises ValueError when the pair has none."""
    async with db.sessionmaker()() as conn:
        row = (
            (
                await conn.execute(
                    text("SELECT override FROM security_fleet_assessments WHERE id = :id FOR UPDATE"),
                    {"id": assessment_id},
                )
            )
            .mappings()
            .first()
        )
        if row is None:
            return False
        if row["override"] is None:
            raise ValueError("The assessment has no override")
        await conn.execute(
            text("UPDATE security_fleet_assessments SET override = NULL, updated_at = now() WHERE id = :id"),
            {"id": assessment_id},
        )
        await record_events(
            conn,
            [{"id": assessment_id, "status": "override_removed", "by": by, "detail": {"override": row["override"]}}],
        )
        await conn.commit()
    return True


async def history(assessment_id: int) -> list[dict] | None:
    """The events of a pair, newest first; None for an unknown pair."""
    async with db.sessionmaker()() as conn:
        if await _locked_free(conn, assessment_id) is None:
            return None
        rows = await conn.execute(
            text("SELECT * FROM security_fleet_assessment_events WHERE assessment_id = :id ORDER BY id DESC LIMIT 100"),
            {"id": assessment_id},
        )
        return [dict(r) for r in rows.mappings()]


async def _locked_free(conn, assessment_id: int):
    return (
        await conn.execute(text("SELECT id FROM security_fleet_assessments WHERE id = :id"), {"id": assessment_id})
    ).first()


# --- retention ------------------------------------------------------------------


async def cleanup(now: datetime) -> dict:
    """Delete what retention allows at `now` and return the number of deleted rows per kind.

    Removed hosts go 30 days after removal with their containers and host findings. An image goes
    with its findings once no container of a non-removed host runs it and it was last used (else
    last scanned) more than 30 days ago. An assessment goes 90 days after it lost its last present
    finding; `absent` and `present` events record when that happened. A row a session is analysing
    stays until the session ends.
    """
    cutoff = now - HOST_RETENTION
    image_cutoff = now - IMAGE_RETENTION
    stale = now - ASSESSMENT_RETENTION
    async with db.sessionmaker()() as conn:
        gone = (
            (
                # Locked until commit: an inventory snapshot that restores one of these hosts
                # meanwhile either waits for the deletion or, having committed first, makes the
                # re-checked condition false so the host is skipped.
                await conn.execute(
                    text("SELECT key FROM security_fleet_hosts WHERE removed_at < :cutoff ORDER BY key FOR UPDATE"),
                    {"cutoff": cutoff},
                )
            )
            .scalars()
            .all()
        )
        host_findings = (
            await conn.execute(
                text("DELETE FROM security_fleet_findings WHERE subject_kind = 'host' AND subject_key = ANY(:keys)"),
                {"keys": gone},
            )
        ).rowcount
        await conn.execute(text("DELETE FROM security_fleet_host_scans WHERE host_key = ANY(:keys)"), {"keys": gone})
        hosts = (
            await conn.execute(text("DELETE FROM security_fleet_hosts WHERE key = ANY(:keys)"), {"keys": gone})
        ).rowcount

        unused = """NOT EXISTS (
            SELECT 1 FROM security_fleet_containers c JOIN security_fleet_hosts h ON h.key = c.host_key
            WHERE c.image_id = {image} AND h.removed_at IS NULL)"""
        images = (
            (
                await conn.execute(
                    text(f"""DELETE FROM security_fleet_images i
                            WHERE {unused.format(image="i.image_id")}
                              AND COALESCE(i.last_used_at, i.scanned_at, i.findings_scanned_at, '-infinity')
                                  < :cutoff
                            RETURNING image_id"""),
                    {"cutoff": image_cutoff},
                )
            )
            .scalars()
            .all()
        )
        image_findings = (
            await conn.execute(
                text(f"""DELETE FROM security_fleet_findings f WHERE f.subject_kind = 'image'
                          AND (f.subject_key = ANY(:images)
                               OR (NOT EXISTS (SELECT 1 FROM security_fleet_images i WHERE i.image_id = f.subject_key)
                                   AND {unused.format(image="f.subject_key")} AND f.scanned_at < :cutoff))"""),
                {"images": images, "cutoff": image_cutoff},
            )
        ).rowcount

        states = (
            (
                await conn.execute(
                    text(f"""WITH {PRESENT_CTE},
                            marks AS (
                                SELECT DISTINCT ON (assessment_id) assessment_id, status, created_at
                                FROM security_fleet_assessment_events WHERE status IN ('absent', 'present')
                                ORDER BY assessment_id, id DESC
                            )
                            SELECT a.id, a.status, p.advisory_id IS NOT NULL AS present, m.status AS mark,
                                   m.created_at AS marked_at
                            FROM security_fleet_assessments a
                            LEFT JOIN pairs p ON p.advisory_id = a.advisory_id AND p.package = a.package
                                AND p.installed_version = a.installed_version
                            LEFT JOIN marks m ON m.assessment_id = a.id"""),
                )
            )
            .mappings()
            .all()
        )
        marks, expired = [], []
        for row in states:
            if row["present"] and row["mark"] == "absent":
                marks.append({"id": row["id"], "status": "present", "at": now})
            elif not row["present"] and row["mark"] != "absent":
                marks.append({"id": row["id"], "status": "absent", "at": now})
            elif not row["present"] and row["marked_at"] < stale and row["status"] != "analyzing":
                expired.append(row["id"])
        await record_events(conn, marks)
        assessments = (
            await conn.execute(text("DELETE FROM security_fleet_assessments WHERE id = ANY(:ids)"), {"ids": expired})
        ).rowcount
        await conn.commit()
    return {
        "hosts": hosts,
        "host_findings": host_findings,
        "images": len(images),
        "image_findings": image_findings,
        "assessments": assessments,
    }
