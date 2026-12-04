"""Standing fleet facts: notes admins keep about part of the fleet, given to every assessment they match.

A note is evidence like an answer, but it outlives a single advisory. It applies to a host, and to a
container on it, when every scope field it sets matches. A change to the notes changes the evidence of
the pairs they match, so `security_fleet.sync_assessments` queues those pairs again.
"""

from __future__ import annotations

import logging
from typing import Any

from sqlalchemy import text

from . import db
from .security_fleet_models import NoteInput, image_repository

logger = logging.getLogger(__name__)

MAX_NOTES = 500
# UTF-8 bytes of facts that may apply to one host. The facts of a host reach every session task
# that rates one of its findings, and the task is capped (`security_fleet_assess.TASK_LIMIT`).
HOST_BUDGET = 16_000
COLUMNS = """id, host_key AS host, group_name, group_value, compose_project, compose_service, image, fact,
    created_by, created_at, updated_by, updated_at"""
# Scope fields of a note, in display order.
SCOPE = ("host", "group_name", "group_value", "compose_project", "compose_service", "image")
CONTAINER_SCOPE = ("compose_project", "compose_service", "image")


class TooManyNotes(Exception):
    """The fleet already has `MAX_NOTES` notes."""


class OverBudget(Exception):
    """The facts that apply to one host would exceed `HOST_BUDGET`."""


def scope(note) -> dict[str, str]:
    return {field: note[field] for field in SCOPE if note[field] is not None}


def matches(note, host: dict, container: dict | None) -> bool:
    """Whether the note applies to the host, and to the container when it scopes containers.

    `host` needs `key` and `groups`; `container` needs `compose_project`, `compose_service` and
    `image_ref`. A note that scopes containers never matches a host's own packages (`container` None).
    """
    if note["host"] is not None and note["host"] != host["key"]:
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


def _carriers(subject_kind: str, host: dict) -> list[dict | None]:
    # An image subject is carried by the host's containers of that image; a host subject by the host itself.
    return host["containers"] if subject_kind == "image" else [None]


class Matcher:
    """Matches notes against subjects, once per subject and host however many pairs share them."""

    def __init__(self, notes: list[dict]):
        self.notes = notes
        self._cache: dict[tuple[str, str, str], tuple[int, ...]] = {}

    def _matched(self, subject: dict, host: dict) -> tuple[int, ...]:
        key = (subject["kind"], subject["key"], host["key"])
        found = self._cache.get(key)
        if found is None:
            carriers = _carriers(subject["kind"], host)
            found = self._cache[key] = tuple(
                note["id"] for note in self.notes if any(matches(note, host, c) for c in carriers)
            )
        return found

    def for_subjects(self, subjects: list[dict]) -> list[dict]:
        """The notes that match a pair's subjects, each with the hosts it matched."""
        if not self.notes:
            return []
        hosts: dict[int, set[str]] = {}
        for subject in subjects:
            for host in subject["hosts"]:
                for note_id in self._matched(subject, host):
                    hosts.setdefault(note_id, set()).add(host["key"])
        return [
            {"id": note["id"], "fact": note["fact"], "scope": scope(note), "hosts": sorted(hosts[note["id"]])}
            for note in self.notes
            if note["id"] in hosts
        ]


async def stored(conn) -> list[dict[str, Any]]:
    rows = await conn.execute(text(f"SELECT {COLUMNS} FROM security_fleet_notes ORDER BY id"))
    return [dict(row) for row in rows.mappings().all()]


async def _current_hosts(conn) -> dict[str, dict]:
    """Present hosts with their groups and containers, read in one statement so they are consistent."""
    hosts: dict[str, dict] = {}
    rows = await conn.execute(text("""SELECT h.key, h.groups, c.name, c.compose_project, c.compose_service, c.image_ref
                FROM security_fleet_hosts h
                LEFT JOIN security_fleet_containers c ON c.host_key = h.key
                WHERE h.removed_at IS NULL ORDER BY h.key"""))
    for row in rows.mappings().all():
        host = hosts.setdefault(row["key"], {"key": row["key"], "groups": row["groups"], "containers": []})
        if row["name"] is not None:
            host["containers"].append({k: row[k] for k in ("compose_project", "compose_service", "image_ref")})
    return hosts


def _host_matches(note, host: dict) -> bool:
    return matches(note, host, None) or any(matches(note, host, c) for c in host["containers"])


def _matched_hosts(notes: list[dict], hosts: dict[str, dict]) -> dict[int, list[str]]:
    return {note["id"]: sorted(key for key, host in hosts.items() if _host_matches(note, host)) for note in notes}


def _size(note) -> int:
    return len(note["fact"].encode())


def _check_budget(before: dict | None, after: dict, notes: list[dict], hosts: dict[str, dict]) -> None:
    """Reject a change only where it adds to a host's facts and leaves them over `HOST_BUDGET`.

    `notes` are all notes with the change in place; `before` is the changed note as it was (None for
    a new one). A host already over the budget, for example after an inventory change, does not block
    changes elsewhere, nor one that makes its own facts smaller.
    """
    for key, host in hosts.items():
        if not _host_matches(after, host):
            continue
        load = sum(_size(note) for note in notes if _host_matches(note, host))
        previous = load - _size(after) + (_size(before) if before is not None and _host_matches(before, host) else 0)
        if load > HOST_BUDGET and load > previous:
            raise OverBudget(
                f"The standing facts for {key} would exceed {HOST_BUDGET} bytes. Shorten or combine facts."
            )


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
    """Apply the changed notes to the assessments now. The note is stored either way: if this fails,
    the next security poll applies it, so the caller still gets the stored note."""
    from . import security_fleet

    try:
        await security_fleet.sync_assessments()
    except Exception:
        logger.exception("Could not apply changed standing facts; the next security poll applies them")


async def _saved(conn, note_id: int, before: dict | None) -> dict:
    """Check the budget with the change in place, commit, and return the note with its matched hosts."""
    notes = await stored(conn)
    hosts = await _current_hosts(conn)
    note = next(n for n in notes if n["id"] == note_id)
    _check_budget(before, note, notes, hosts)
    await conn.commit()
    return {**note, "hosts": _matched_hosts([note], hosts)[note_id]}


async def create(body: NoteInput, by: str) -> dict:
    async with db.sessionmaker()() as conn:
        # Serialises writers, so two concurrent requests cannot both pass the limit or the budget.
        await conn.execute(text("LOCK TABLE security_fleet_notes IN SHARE ROW EXCLUSIVE MODE"))
        total = (await conn.execute(text("SELECT count(*) FROM security_fleet_notes"))).scalar_one()
        if total >= MAX_NOTES:
            raise TooManyNotes(f"The fleet has the maximum of {MAX_NOTES} standing facts")
        note_id = (
            await conn.execute(
                text("""INSERT INTO security_fleet_notes (host_key, group_name, group_value, compose_project,
                            compose_service, image, fact, created_by, updated_by)
                        VALUES (:host_key, :group_name, :group_value, :compose_project, :compose_service,
                            :image, :fact, :by, :by)
                        RETURNING id"""),
                _values(body, by),
            )
        ).scalar_one()
        note = await _saved(conn, note_id, None)
    await _resync()
    return note


async def update(note_id: int, body: NoteInput, by: str) -> dict | None:
    async with db.sessionmaker()() as conn:
        await conn.execute(text("LOCK TABLE security_fleet_notes IN SHARE ROW EXCLUSIVE MODE"))
        before = (
            (await conn.execute(text(f"SELECT {COLUMNS} FROM security_fleet_notes WHERE id = :id"), {"id": note_id}))
            .mappings()
            .first()
        )
        if before is None:
            return None
        found = (
            await conn.execute(
                text("""UPDATE security_fleet_notes SET host_key = :host_key, group_name = :group_name,
                            group_value = :group_value, compose_project = :compose_project,
                            compose_service = :compose_service, image = :image, fact = :fact,
                            updated_by = :by, updated_at = now()
                        WHERE id = :id RETURNING id"""),
                {**_values(body, by), "id": note_id},
            )
        ).first()
        if found is None:
            return None
        note = await _saved(conn, note_id, dict(before))
    await _resync()
    return note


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
        hosts = await _current_hosts(conn)
    matched = _matched_hosts(notes, hosts)
    return [{**note, "hosts": matched[note["id"]]} for note in notes]
