"""Fleet overview, host detail and alerting summary over the stored inventory, findings and assessments."""

from __future__ import annotations

from collections import Counter
from datetime import datetime, timezone
from typing import Any

from sqlalchemy import text

from . import db
from .security_fleet import (
    ARMED,
    PRESENT_CTE,
    RATINGS,
    SEVERITIES,
    TRACKED_CTE,
    PairKey,
    assess_ranks,
    classify_host,
    effective_rating,
    pair_key,
)
from .security_fleet_config import configuration_link

CLASS_ORDER = {"critical": 0, "relevant": 1, "clean": 2, "unknown": 3}
RATING_ORDER = {rating: index for index, rating in enumerate(RATINGS)}
ARMED_LIMIT = 1000
REMOVED_DAYS = 30

# Tracked pairs with the images and hosts whose present findings carry them; the caller maps
# images to the non-removed hosts running them.
FLEET_PAIRS = f"""WITH {PRESENT_CTE}, {TRACKED_CTE},
    subjects AS (
        SELECT advisory_id, package, installed_version,
               array_agg(DISTINCT subject_key) FILTER (WHERE subject_kind = 'image') AS images,
               array_agg(DISTINCT subject_key) FILTER (WHERE subject_kind = 'host') AS hosts
        FROM present GROUP BY advisory_id, package, installed_version
    )
    SELECT t.*, s.images, s.hosts FROM tracked t
    JOIN subjects s ON s.advisory_id = t.advisory_id AND s.package = t.package
        AND s.installed_version = t.installed_version"""

HOST_COLUMNS = """h.key, h.display_name, h.kind, h.groups, h.inventory_ref, h.coverage, h.coverage_reason,
    h.facts->'os' AS os, h.facts->>'kernel' AS kernel, h.facts->'docker' AS docker,
    (jsonb_typeof(h.facts->'packages') = 'object' AND h.facts->'packages' <> '{}'::jsonb) AS has_packages,
    s.scanned_at AS packages_scanned_at, h.observed_at, h.removed_at, h.updated_at"""

CONTAINER_COLUMNS = """c.host_key, c.name, c.image_id, c.image_ref, c.repo_digests, c.compose_project,
    c.compose_service, i.scan, i.gap_reason, i.repositories, i.scanned_at, i.findings_scanned_at, i.repository_id"""


def current_rating(row) -> str | None:
    """The model rating, but only while it describes the current evidence.

    A rating of superseded evidence (another host now runs the image, an answer arrived) stays
    in `report` for reference. Until the pair is rated again it counts as unrated, so it falls back
    to the conservative default instead of keeping a host clean on an outdated verdict.
    """
    if row["rating"] and row["rated_fingerprint"] == row["evidence_fingerprint"]:
        return row["rating"]
    return None


def _pair(row) -> dict[str, Any]:
    severity = SEVERITIES[row["rank"] - 1]
    rating = current_rating(row)
    rated = bool(rating or row["override"])
    report = row["report"] or {}
    return {
        "severity": severity,
        "known_exploited": row["known_exploited"],
        "effective_rating": effective_rating(rating, row["override"], severity, row["known_exploited"]),
        "rated": rated,
        "pending": row["assessed"] and not rated,
        "assessment_id": row["id"],
        "status": row["status"],
        "since": row["created_at"],
        "rationale": report.get("rationale"),
        "recommended_action": report.get("recommended_action"),
        "questions": report.get("questions") or [],
        "affected_hosts": report.get("affected_hosts") or [],
        "answers": row["answers"] or [],
        "override": row["override"],
        "session_id": row["session_id"],
    }


def _image_status(row) -> str:
    if row["scan"] is None:
        return "not_listed"
    if row["scan"] == "gap":
        return "gap"
    return "scanned" if row["findings_scanned_at"] is not None else "not_reported"


def _container(row) -> dict[str, Any]:
    return {
        "name": row["name"],
        "image_id": row["image_id"],
        "image_ref": row["image_ref"],
        "image_status": _image_status(row),
    }


def _host(row, containers: list[dict], pairs: list[dict]) -> dict[str, Any]:
    """Overview entry of a non-removed host; `pairs` are the tracked pairs present on it."""
    packages_scan = None
    if row["has_packages"]:
        packages_scan = "scanned" if row["packages_scanned_at"] is not None else "not_reported"
    fully_scanned = (
        row["coverage"] == "ok"
        and all(c["image_status"] == "scanned" for c in containers)
        and packages_scan != "not_reported"
    )
    counts = {rating: 0 for rating in RATINGS} | {"pending": 0}
    for pair in pairs:
        if pair["effective_rating"] is not None:
            counts[pair["effective_rating"]] += 1
        counts["pending"] += pair["pending"]
    return {
        "key": row["key"],
        "display_name": row["display_name"],
        "kind": row["kind"],
        "groups": row["groups"],
        "coverage": row["coverage"],
        "coverage_reason": row["coverage_reason"],
        "class": classify_host(row["coverage"], fully_scanned, [p["effective_rating"] for p in pairs]),
        "fully_scanned": fully_scanned,
        "packages_scan": packages_scan,
        "counts": counts,
        "containers": containers,
    }


def _sort_key(host: dict) -> tuple:
    armed = host["counts"]["urgent"] + host["counts"]["unconfirmed"] if host["class"] == "critical" else 0
    return (CLASS_ORDER[host["class"]], -armed, host["key"])


async def _rows(conn, sql: str, params: dict | None = None) -> list:
    return (await conn.execute(text(sql), params or {})).mappings().all()


async def _fleet(conn) -> tuple[list[dict], dict[PairKey, dict], list]:
    """Classified non-removed hosts sorted per the page, tracked pairs, and their container rows."""
    tracked = await _rows(conn, FLEET_PAIRS, {"assess_ranks": assess_ranks()})
    container_rows = await _rows(
        conn,
        f"""SELECT {CONTAINER_COLUMNS} FROM security_fleet_containers c
            JOIN security_fleet_hosts h ON h.key = c.host_key AND h.removed_at IS NULL
            LEFT JOIN security_fleet_images i ON i.image_id = c.image_id
            ORDER BY c.host_key, c.name""",
    )
    containers: dict[str, list[dict]] = {}
    image_hosts: dict[str, set[str]] = {}
    for row in container_rows:
        containers.setdefault(row["host_key"], []).append(_container(row))
        image_hosts.setdefault(row["image_id"], set()).add(row["host_key"])
    pairs = {pair_key(row): _pair(row) for row in tracked}
    by_host: dict[str, list[dict]] = {}
    for row in tracked:
        hosts = set(row["hosts"] or [])
        for image_id in row["images"] or []:
            hosts |= image_hosts.get(image_id, set())
        for host_key in hosts:
            by_host.setdefault(host_key, []).append(pairs[pair_key(row)])
    host_rows = await _rows(
        conn,
        f"""SELECT {HOST_COLUMNS} FROM security_fleet_hosts h
            LEFT JOIN security_fleet_host_scans s ON s.host_key = h.key WHERE h.removed_at IS NULL""",
    )
    hosts = [_host(row, containers.get(row["key"], []), by_host.get(row["key"], [])) for row in host_rows]
    hosts.sort(key=_sort_key)
    return hosts, pairs, container_rows


def _gaps(container_rows: list) -> list[dict]:
    gaps: dict[str, dict] = {}
    for row in container_rows:
        status = _image_status(row)
        if status == "scanned":
            continue
        gap = gaps.setdefault(
            row["image_id"],
            {
                "image_id": row["image_id"],
                "status": status,
                "gap_reason": row["gap_reason"],
                "repositories": row["repositories"] or [],
                "image_refs": set(),
                "hosts": set(),
            },
        )
        if row["image_ref"]:
            gap["image_refs"].add(row["image_ref"])
        gap["hosts"].add(row["host_key"])
    return [
        {**gap, "image_refs": sorted(gap["image_refs"]), "hosts": sorted(gap["hosts"])}
        for _, gap in sorted(gaps.items())
    ]


async def overview() -> dict:
    """The fleet page: class counts, classified hosts, image coverage gaps, recently removed hosts."""
    async with db.sessionmaker()() as conn:
        hosts, pairs, container_rows = await _fleet(conn)
        configuration = await configuration_link(conn)
        removed = await _rows(
            conn,
            f"""SELECT key, display_name, kind, groups, removed_at FROM security_fleet_hosts
                WHERE removed_at >= now() - interval '{REMOVED_DAYS} days' ORDER BY key""",
        )
    classes = Counter(host["class"] for host in hosts)
    return {
        "counts": {name: classes[name] for name in CLASS_ORDER}
        | {"pending": sum(p["pending"] for p in pairs.values())},
        "hosts": hosts,
        "gaps": _gaps(container_rows),
        "removed": [dict(row) for row in removed],
        "configuration_repository": (
            {key: configuration["link"][key] for key in ("repo_slug", "branch")} if configuration["link"] else None
        ),
        "configuration_reason": configuration["reason"],
    }


async def summary() -> dict:
    """Counts and armed pairs for alerting; armed entries carry whether a rating backs them.

    The armed list holds at most `ARMED_LIMIT` entries: rated before unrated, urgent before
    unconfirmed, then by key, so truncation drops the unrated defaults first.
    """
    async with db.sessionmaker()() as conn:
        hosts, pairs, _ = await _fleet(conn)

    def _armed_order(key: PairKey) -> tuple:
        return (not pairs[key]["rated"], pairs[key]["effective_rating"] != "urgent", key)

    classes = Counter(host["class"] for host in hosts)
    pending = [pair for pair in pairs.values() if pair["pending"]]
    armed = sorted((key for key, pair in pairs.items() if pair["effective_rating"] in ARMED), key=_armed_order)
    return {
        "generated_at": datetime.now(timezone.utc),
        "hosts": {"total": len(hosts)} | {name: classes[name] for name in CLASS_ORDER},
        "ratings": {rating: sum(p["effective_rating"] == rating for p in pairs.values()) for rating in RATINGS},
        "pending": len(pending),
        "oldest_pending_since": min((p["since"] for p in pending if p["since"] is not None), default=None),
        "failed": sum(p["status"] == "failed" for p in pairs.values()),
        "armed_total": len(armed),
        "armed_truncated": len(armed) > ARMED_LIMIT,
        "armed": [
            {
                "advisory_id": key[0],
                "package": key[1],
                "installed_version": key[2],
                "rating": pairs[key]["effective_rating"],
                "rated": pairs[key]["rated"],
                "since": pairs[key]["since"],
            }
            for key in armed[:ARMED_LIMIT]
        ],
    }


UNRATED = {
    "effective_rating": None,
    "rated": False,
    "pending": False,
    "assessment_id": None,
    "status": None,
    "rationale": None,
    "recommended_action": None,
    "questions": [],
    "affected_hosts": [],
    "answers": [],
    "override": None,
    "session_id": None,
}


async def host_detail(key: str) -> dict | None:
    """One host, also a removed one, with its containers and all findings of every severity."""
    async with db.sessionmaker()() as conn:
        rows = await _rows(
            conn,
            f"""SELECT {HOST_COLUMNS} FROM security_fleet_hosts h
                LEFT JOIN security_fleet_host_scans s ON s.host_key = h.key WHERE h.key = :key""",
            {"key": key},
        )
        if not rows:
            return None
        host = rows[0]
        container_rows = await _rows(
            conn,
            f"""SELECT {CONTAINER_COLUMNS} FROM security_fleet_containers c
                LEFT JOIN security_fleet_images i ON i.image_id = c.image_id
                WHERE c.host_key = :key ORDER BY c.name""",
            {"key": key},
        )
        own = """SELECT f.* FROM security_fleet_findings f
                 WHERE (f.subject_kind = 'host' AND f.subject_key = :key)
                    OR (f.subject_kind = 'image'
                        AND f.subject_key IN (SELECT image_id FROM security_fleet_containers WHERE host_key = :key))"""
        findings = await _rows(
            conn,
            f"""SELECT f.subject_kind, f.subject_key, f.advisory_id, f.package, f.installed_version,
                       f.fixed_version, f.severity, f.target, f.scanned_at, a.title,
                       COALESCE(i.known_exploited, false) AS known_exploited
                FROM ({own}) f
                LEFT JOIN security_fleet_advisories a ON a.advisory_id = f.advisory_id
                LEFT JOIN security_incidents i ON i.advisory_id = f.advisory_id""",
            {"key": key},
        )
        tracked = await _rows(
            conn,
            f"""WITH {PRESENT_CTE}, {TRACKED_CTE}, own AS ({own})
                SELECT t.* FROM tracked t WHERE EXISTS (
                    SELECT 1 FROM own o WHERE o.advisory_id = t.advisory_id AND o.package = t.package
                        AND o.installed_version = t.installed_version)""",
            {"key": key, "assess_ranks": assess_ranks()},
        )
    pairs = {pair_key(row): _pair(row) for row in tracked}
    names: dict[str, list[str]] = {}
    containers = []
    for row in container_rows:
        names.setdefault(row["image_id"], []).append(row["name"])
        containers.append(
            _container(row)
            | {
                "compose_project": row["compose_project"],
                "compose_service": row["compose_service"],
                "repo_digests": row["repo_digests"],
                "image": {
                    "gap_reason": row["gap_reason"],
                    "repositories": row["repositories"] or [],
                    "scanned_at": row["scanned_at"],
                    "findings_scanned_at": row["findings_scanned_at"],
                    "repository_id": row["repository_id"],
                },
            }
        )
    items = []
    for f in findings:
        pair = pairs.get(pair_key(f))
        state = UNRATED if pair is None else {k: v for k, v in pair.items() if k in UNRATED}
        items.append(
            {
                "subject_kind": f["subject_kind"],
                "subject_key": f["subject_key"],
                "containers": names.get(f["subject_key"], []) if f["subject_kind"] == "image" else [],
                "target": f["target"],
                "advisory_id": f["advisory_id"],
                "title": f["title"],
                "package": f["package"],
                "installed_version": f["installed_version"],
                "fixed_version": f["fixed_version"],
                "severity": f["severity"],
                "known_exploited": f["known_exploited"],
                "scanned_at": f["scanned_at"],
                **state,
            }
        )
    items.sort(
        key=lambda i: (
            RATING_ORDER.get(i["effective_rating"], len(RATINGS)),
            -SEVERITIES.index(i["severity"]),
            i["advisory_id"],
            i["package"],
            i["installed_version"],
            i["subject_kind"],
            i["subject_key"],
            i["target"],
        )
    )
    entry = {
        "inventory_ref": host["inventory_ref"],
        "os": host["os"],
        "kernel": host["kernel"],
        "docker": host["docker"],
        "observed_at": host["observed_at"],
        "removed_at": host["removed_at"],
        "updated_at": host["updated_at"],
        "packages_scanned_at": host["packages_scanned_at"],
    }
    if host["removed_at"] is None:
        summary = _host(host, [_container(row) for row in container_rows], list(pairs.values()))
        del summary["containers"]
    else:
        summary = {
            **{k: host[k] for k in ("key", "display_name", "kind", "groups", "coverage", "coverage_reason")},
            "class": None,
            "fully_scanned": None,
            "packages_scan": None,
            "counts": None,
        }
    return {"host": summary | entry, "containers": containers, "findings": items}
