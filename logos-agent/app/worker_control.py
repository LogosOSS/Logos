"""Core-side heartbeat, worker resources, and bounded requests for runner-owned data."""

from __future__ import annotations

import asyncio
import logging
import os
import time
from dataclasses import dataclass
from datetime import datetime
from uuid import UUID, uuid4

from fastapi import APIRouter, Depends, HTTPException, Request
from pydantic import BaseModel, Field
from sqlalchemy import text

from . import controls, db, memory_budget, worker_auth

router = APIRouter()
logger = logging.getLogger(__name__)
_last_logged_state: tuple[str, bool, float] | None = None


class Resources(BaseModel):
    session_memory_mb: int = Field(gt=0)
    budget_mb: int = Field(ge=0)
    host_mb: int | None = Field(default=None, gt=0)
    cloud_relay: bool = True
    held_mb: int = Field(default=0, ge=0)
    memory: dict[int, int] = Field(default_factory=dict, max_length=1024)


class Heartbeat(BaseModel):
    ready: bool
    resources: Resources


@dataclass
class Status:
    worker_id: str
    last_contact: datetime
    healthy: bool
    resources: Resources

    def description(self) -> str:
        state = "online" if self.healthy else "unavailable"
        return f"Worker {self.worker_id} {state}, last contact {self.last_contact:%Y-%m-%d %H:%M:%S %Z}"


def runner_controls(state: controls.Controls, worker: Status | None) -> controls.Controls:
    resources = worker.resources if worker else None
    return controls.replace(
        state,
        remote=True,
        configured_memory_mb=resources.session_memory_mb if resources else None,
        reported_budget=(
            memory_budget.Budget(resources.budget_mb, resources.host_mb, "worker heartbeat") if resources else None
        ),
    )


async def status() -> Status | None:
    async with db.sessionmaker()() as conn:
        row = (await conn.execute(text("""
            SELECT worker_id, last_contact, ready AND last_contact > now() - INTERVAL '30 seconds' AS healthy,
                   resources FROM agent_worker_registry
        """))).mappings().one_or_none()
    return Status(**{**row, "resources": Resources.model_validate(row["resources"])}) if row else None


@router.post("/heartbeat")
async def heartbeat(body: Heartbeat, request: Request, name: str = Depends(worker_auth.credential)) -> dict:
    async with db.sessionmaker()() as conn:
        registered = await conn.scalar(
            text("""
            INSERT INTO agent_worker_registry (environment, worker_id, installation_id, last_contact, ready, resources)
            VALUES (:env, :name, :installation, now(), :ready, CAST(:resources AS jsonb))
            ON CONFLICT (singleton) DO UPDATE SET last_contact = now(), ready = EXCLUDED.ready,
                resources = EXCLUDED.resources
            WHERE agent_worker_registry.environment = EXCLUDED.environment
              AND agent_worker_registry.worker_id = EXCLUDED.worker_id
              AND agent_worker_registry.installation_id = EXCLUDED.installation_id
            RETURNING last_contact
            """),
            {
                "env": os.environ["LOGOS_AGENT_ENVIRONMENT"],
                "name": name,
                "installation": request.state.installation_id,
                "ready": body.ready,
                "resources": body.resources.model_dump_json(),
            },
        )
        if registered is None:
            raise HTTPException(409, "A different worker installation is bound to this environment")
        # A legacy local session must finish on its original engine. Starting the
        # first remote scheduler would leave it stranded after a partial cutover.
        if await conn.scalar(text("""SELECT EXISTS (SELECT 1 FROM agent_sessions WHERE worker_id IS NULL
                                AND status IN ('starting', 'running', 'paused', 'finalizing'))""")):
            raise HTTPException(409, "Drain the local agent sessions before registering the worker")
        await conn.commit()
    global _last_logged_state
    now = time.monotonic()
    if not _last_logged_state or _last_logged_state[:2] != (name, body.ready) or now - _last_logged_state[2] >= 30:
        log_name = name.replace("\r", "").replace("\n", "")
        logger.info("Worker %s ready=%s, last contact %s", log_name, body.ready, registered.isoformat())
        _last_logged_state = (name, body.ready, now)
    return {"last_contact": registered, "commands": _take_commands(name) if body.ready else []}


@dataclass
class Pending:
    owner: str
    command: dict
    reply: asyncio.Future
    sent: bool = False


# The Core agent API runs one process. Only operator requests waiting on this
# process live here. Execution claims, results and volume cleanup survive it.
_pending: dict[UUID, Pending] = {}


def _take_commands(owner: str) -> list[dict]:
    commands = []
    for key, pending in _pending.items():
        if pending.owner == owner and not pending.sent:
            commands.append({"id": str(key), **pending.command})
            pending.sent = True
    return commands


async def call(owner: str | None, operation: str, **arguments) -> bytes:
    active = await status()
    if not active or not active.healthy or (owner and active.worker_id != owner):
        raise HTTPException(503, "The assigned agent worker is unavailable")
    if len(_pending) >= 64:
        raise HTTPException(503, "The agent worker has too many pending operator requests")
    key = uuid4()
    reply = asyncio.get_running_loop().create_future()
    _pending[key] = Pending(active.worker_id, {"operation": operation, "arguments": arguments}, reply)
    try:
        async with asyncio.timeout(35):
            return await reply
    except TimeoutError:
        raise HTTPException(503, "The agent worker did not answer in time") from None
    finally:
        _pending.pop(key, None)


@router.post("/replies/{key}")
async def receive_reply(
    key: UUID, request: Request, code: int, owner: str = Depends(worker_auth.require_worker)
) -> dict:
    from .config import settings

    pending = _pending.get(key)
    if pending is None or not pending.sent or pending.reply.done() or pending.owner != owner:
        raise HTTPException(404, "Operator request has ended")
    limit = {
        "screenshot": settings.screenshot_max_bytes,
        "messages": 512 * 1024,
        "assessment": 1024 * 1024,
        "storage": 2 * 1024 * 1024,
    }.get(pending.command["operation"], 1024)
    content = bytearray()
    async for chunk in request.stream():
        if len(content) + len(chunk) > limit:
            raise HTTPException(413, "Worker reply exceeded its size limit")
        content.extend(chunk)
    if pending.reply.done():
        raise HTTPException(404, "Operator request has ended")
    if code == 200:
        pending.reply.set_result(bytes(content))
    else:
        pending.reply.set_exception(HTTPException(404 if code == 404 else 503, "Worker data unavailable"))
    return {"ok": True}


class PendingVolumes(BaseModel):
    # The last entry the worker has seen in this sweep: an entry it cannot remove must not hide the ones after it.
    after: int = Field(default=0, ge=0)


@router.post("/volumes/pending")
async def pending_volumes(page: PendingVolumes, _: str = Depends(worker_auth.require_worker)) -> list[dict]:
    async with db.sessionmaker()() as conn:
        rows = (
            (
                await conn.execute(
                    text("SELECT * FROM agent_worker_cleanup WHERE id > :after ORDER BY id LIMIT 100"),
                    {"after": page.after},
                )
            )
            .mappings()
            .all()
        )
    return [dict(row) for row in rows]


@router.post("/volumes/{key}/removed")
async def volumes_removed(key: int, _: str = Depends(worker_auth.require_worker)) -> dict:
    async with db.sessionmaker()() as conn:
        await conn.execute(text("DELETE FROM agent_worker_cleanup WHERE id = :id"), {"id": key})
        await conn.commit()
    return {"ok": True}
