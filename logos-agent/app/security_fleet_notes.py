"""Standing fleet facts: notes admins keep about part of the fleet, given to every assessment they match.

A note is evidence like an answer, but it outlives a single advisory. It applies to a host, and to a
container on it, when every scope field it sets matches. A change to the notes changes the evidence of
the pairs they match, so `security_fleet.sync_assessments` queues those pairs again.
"""

from __future__ import annotations

from typing import Any

from sqlalchemy import text

from . import db
from .security_fleet_models import NoteInput, image_repository

MAX_NOTES = 500
COLUMNS = """id, host_key, group_name, group_value, compose_project, compose_service, image, fact,
    created_by, created_at, updated_by, updated_at"""
# Scope fields of the stored row, in display order.
SCOPE = ("host_key", "group_name", "group_value", "compose_project", "compose_service", "image")
CONTAINER_SCOPE = ("compose_project", "compose_service", "image")


class TooManyNotes(Exception):
    """The fleet already has `MAX_NOTES` notes."""


def scope(note) -> dict[str, str]:
    return {field: note[field] for field in SCOPE if note[field] is not None}


def matches(note, host: dict, container: dict | None) -> bool:
    """Whether the note applies to the host, and to the container when it scopes containers.

    `host` needs `key` and `groups`; `container` needs `compose_project`, `compose_service` and
    `image_ref`. A note that scopes containers never matches a host's own packages (`container` None).
    """
    if note["host_key"] is not None and note["host_key"] != host["key"]:
        return False
    if note["group_name"] is not None and (host.get("groups") or {}).get(note["group_name"]) != note["group_value"]:
        return False
    if not any(note[field] is not None for field in CONTAINER_SCOPE):
        return True
    if container is None:
        return False
    if note["compose_project"] is not None and container.get("compose_project") != note["compose_project"]:
        return False
    if note["compose_service"] is not None and container.get("compose_service") != note["compose_service"]:
        return False
    return note["image"] is None or image_repository(container.get("image_ref")) == note["image"]


async def stored(conn) -> list[dict[str, Any]]:
    return [
        dict(row)
        for row in (await conn.execute(text(f"SELECT {COLUMNS} FROM security_fleet_notes ORDER BY id")))
        .mappings()
        .all()
    ]


def subject_notes(notes: list[dict], subjects: list[dict]) -> list[dict]:
    """The notes that match the hosts and containers of a pair's subjects, each with the hosts it matched."""
    hosts: dict[int, set[str]] = {}
    for subject in subjects:
        for host in subject["hosts"]:
            # An image subject is carried by the host's containers; a host subject by the host itself.
            carriers = host["containers"] if subject["kind"] == "image" else [None]
            for note in notes:
                if any(matches(note, host, container) for container in carriers):
                    hosts.setdefault(note["id"], set()).add(host["key"])
    return [
        {"id": note["id"], "fact": note["fact"], "scope": scope(note), "hosts": sorted(hosts[note["id"]])}
        for note in notes
        if note["id"] in hosts
    ]


def _values(body: NoteInput, by: str) -> dict[str, Any]:
    return {
        "host_key": body.host,
        "group_name": body.group_name,
        "group_value": body.group_value,
        "compose_project": body.compose_project,
        "compose_service": body.compose_service,
        "image": body.image,
        "fact": body.fact,
        "by": by,
    }


async def _resync() -> None:
    from . import security_fleet

    await security_fleet.sync_assessments()


async def create(body: NoteInput, by: str) -> dict:
    async with db.sessionmaker()() as conn:
        # Serialises creators, so two concurrent requests cannot both pass the limit.
        await conn.execute(text("LOCK TABLE security_fleet_notes IN SHARE ROW EXCLUSIVE MODE"))
        total = (await conn.execute(text("SELECT count(*) FROM security_fleet_notes"))).scalar_one()
        if total >= MAX_NOTES:
            raise TooManyNotes(f"The fleet has the maximum of {MAX_NOTES} standing facts")
        row = (
            (
                await conn.execute(
                    text(f"""INSERT INTO security_fleet_notes (host_key, group_name, group_value, compose_project,
                                compose_service, image, fact, created_by, updated_by)
                            VALUES (:host_key, :group_name, :group_value, :compose_project, :compose_service,
                                :image, :fact, :by, :by)
                            RETURNING {COLUMNS}"""),
                    _values(body, by),
                )
            )
            .mappings()
            .one()
        )
        await conn.commit()
    await _resync()
    return dict(row)


async def update(note_id: int, body: NoteInput, by: str) -> dict | None:
    async with db.sessionmaker()() as conn:
        row = (
            (
                await conn.execute(
                    text(f"""UPDATE security_fleet_notes SET host_key = :host_key, group_name = :group_name,
                                group_value = :group_value, compose_project = :compose_project,
                                compose_service = :compose_service, image = :image, fact = :fact,
                                updated_by = :by, updated_at = now()
                            WHERE id = :id RETURNING {COLUMNS}"""),
                    {**_values(body, by), "id": note_id},
                )
            )
            .mappings()
            .first()
        )
        await conn.commit()
    if row is None:
        return None
    await _resync()
    return dict(row)


async def delete(note_id: int) -> bool:
    async with db.sessionmaker()() as conn:
        deleted = (
            await conn.execute(text("DELETE FROM security_fleet_notes WHERE id = :id RETURNING id"), {"id": note_id})
        ).first()
        await conn.commit()
    if deleted is None:
        return False
    await _resync()
    return True


async def listing() -> list[dict]:
    """Every note, with the current hosts it matches, so an admin can see a scope that matches nothing."""
    async with db.sessionmaker()() as conn:
        notes = await stored(conn)
        hosts = {
            row["key"]: {"key": row["key"], "groups": row["groups"], "containers": []}
            for row in (
                await conn.execute(text("SELECT key, groups FROM security_fleet_hosts WHERE removed_at IS NULL"))
            )
            .mappings()
            .all()
        }
        for row in (
            (await conn.execute(text("""SELECT c.host_key, c.compose_project, c.compose_service, c.image_ref
                            FROM security_fleet_containers c
                            JOIN security_fleet_hosts h ON h.key = c.host_key AND h.removed_at IS NULL""")))
            .mappings()
            .all()
        ):
            hosts[row["host_key"]]["containers"].append(dict(row))
    result = []
    for note in notes:
        matched = sorted(
            host["key"]
            for host in hosts.values()
            if matches(note, host, None) or any(matches(note, host, c) for c in host["containers"])
        )
        result.append({**note, "hosts": matched})
    return result
