"""Fleet inventory intake; the schema is owned by the webservice's Liquibase."""

from __future__ import annotations

import json
from typing import Any

from fastapi import HTTPException, Request
from sqlalchemy import text

from . import db
from .security_fleet_models import FleetHost, InventoryInput


class StaleSnapshot(Exception):
    """The snapshot is older than the source's last accepted one."""


async def limit_body(request: Request, max_bytes: int) -> None:
    """Reject a POST whose declared body exceeds max_bytes or declares none."""
    declared = request.headers.get("content-length")
    if declared is None:
        if request.method == "POST":
            raise HTTPException(413, "Content-Length is required")
        return
    if not declared.isdigit() or int(declared) > max_bytes:
        raise HTTPException(413, f"Request body exceeds {max_bytes} bytes")


def body_limit(max_bytes: int):
    """Build a route dependency that applies limit_body with a fixed ceiling."""

    async def check(request: Request) -> None:
        await limit_body(request, max_bytes)

    return check


def _facts(host: FleetHost) -> dict[str, Any]:
    return {
        "os": host.os.model_dump() if host.os else None,
        "kernel": host.kernel,
        "packages": host.packages,
        "docker": host.docker.model_dump() if host.docker else None,
    }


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
        key=lambda row: row["name"],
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
                            FROM security_fleet_containers WHERE host_key = ANY(:keys) ORDER BY name"""),
                    {"keys": keys},
                )
            )
            .mappings()
            .all()
        ):
            stored_containers.setdefault(row["host_key"], []).append({k: v for k, v in row.items() if k != "host_key"})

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
