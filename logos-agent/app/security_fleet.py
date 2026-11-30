"""Fleet inventory intake; the schema is owned by the webservice's Liquibase."""

from __future__ import annotations

import json
from datetime import datetime
from typing import Any, Literal

from fastapi.responses import JSONResponse
from sqlalchemy import text

from . import db
from .security_fleet_models import FleetHost, InventoryInput


class StaleSnapshot(Exception):
    """The snapshot is older than the source's last accepted one."""


BODY_LIMITS = {
    "/security/inventory": 8 * 1024 * 1024,
    "/security/scans/trivy": 16 * 1024 * 1024,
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
    return {
        "os": host.os.model_dump() if host.os else None,
        "kernel": host.kernel,
        "packages": host.packages,
        "docker": host.docker.model_dump() if host.docker else None,
    }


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
        existing = {
            row["key"]: row
            for row in (
                await conn.execute(
                    text("""SELECT key, source, kind, display_name, groups, inventory_ref, coverage, coverage_reason,
                                   facts, removed_at FROM security_fleet_hosts WHERE key = ANY(:keys)"""),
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
                    text("""SELECT host_key, name, image_id, image_ref, repo_digests, compose_project, compose_service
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
                                compose_project, compose_service)
                            VALUES (:host_key, :name, :image_id, :image_ref, CAST(:repo_digests AS jsonb),
                                :compose_project, :compose_service)"""),
                    [{**c, "host_key": host.key, "repo_digests": json.dumps(c["repo_digests"])} for c in containers],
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
