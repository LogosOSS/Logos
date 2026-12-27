"""Bind a credential to one environment, dedicated engine installation and worker."""

from __future__ import annotations

import hashlib
import hmac
import json
import os
import re
from pathlib import Path
from uuid import UUID

from fastapi import Depends, HTTPException, Request
from sqlalchemy import text

from . import db


def credential(request: Request) -> str:
    name = request.headers.get("x-logos-worker", "")
    environment = request.headers.get("x-logos-environment", "")
    auth = request.headers.get("authorization", "")
    kind, _, secret = auth.partition(" ")
    try:
        keys = json.loads(Path(os.environ["LOGOS_AGENT_WORKER_KEYS_FILE"]).read_bytes())
        digest = keys.get(name) if isinstance(keys, dict) else None
    except (OSError, KeyError, ValueError):
        digest = None
    if not (
        environment in {"dev", "test", "prod"}
        and environment == os.getenv("LOGOS_AGENT_ENVIRONMENT")
        and re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}", name)
        and kind.lower() == "bearer"
        and 32 <= len(secret) <= 1024
        and isinstance(digest, str)
        and re.fullmatch("[0-9a-f]{64}", digest)
        and hmac.compare_digest(digest, hashlib.sha256(secret.encode()).hexdigest())
    ):
        raise HTTPException(401, "Invalid agent worker credential")
    try:
        request.state.installation_id = UUID(request.headers.get("x-logos-installation", ""))
    except ValueError:
        raise HTTPException(401, "Invalid worker installation") from None
    return name


async def require_worker(request: Request, name: str = Depends(credential)) -> str:
    async with db.sessionmaker()() as conn:
        bound = await conn.scalar(
            text("""SELECT 1 FROM agent_worker_registry WHERE worker_id = :name AND environment = :environment
                    AND installation_id = :installation"""),
            {
                "name": name,
                "environment": os.environ["LOGOS_AGENT_ENVIRONMENT"],
                "installation": request.state.installation_id,
            },
        )
    if not bound:
        raise HTTPException(409, "Register this worker installation first")
    return name


async def require_ready(worker_id: str) -> None:
    async with db.sessionmaker()() as conn:
        ready = await conn.scalar(
            text("""SELECT ready AND last_contact > now() - INTERVAL '30 seconds'
                      FROM agent_worker_registry WHERE worker_id = :name"""),
            {"name": worker_id},
        )
    if not ready:
        raise HTTPException(503, "Worker has no fresh, healthy heartbeat")
