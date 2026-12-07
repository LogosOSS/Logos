"""Authenticated HTTPS interface for the runner's queue, policy and result operations."""

from __future__ import annotations

import hashlib
import json
import time
from datetime import datetime
from functools import lru_cache
from uuid import UUID

from fastapi import APIRouter, Body, Depends, HTTPException
from fastapi.encoders import jsonable_encoder
from pydantic import ValidationError, validate_call
from sqlalchemy import text
from sqlalchemy.ext.asyncio import async_sessionmaker

from . import (  # noqa: F401 - register the two analysis transport modules
    analysis_ingest,
    db,
    inference_settings,
    repo_credentials,
    worker_auth,
    worker_rpc,
)
from .sessions import manager

router = APIRouter()


def install_client() -> None:
    worker_rpc.enabled = True


@worker_rpc.write
async def retry_session(session_id: int, note: str) -> int | None:
    # A worker restart loses its HTTP request ID. A pending check watch or
    # failure sweep still names the same parent; reuse its existing successor.
    async with db.sessionmaker()() as conn:
        ref = await conn.scalar(
            text("SELECT trigger_ref FROM agent_sessions WHERE id = :id FOR UPDATE"), {"id": session_id}
        )
        if not ref:
            return None
        successor = await conn.scalar(
            text("SELECT id FROM agent_sessions WHERE trigger_ref = :ref AND id > :id " "ORDER BY id LIMIT 1"),
            {"ref": ref, "id": session_id},
        )
        if successor:
            return successor
        # The outer request transaction holds the parent lock through enqueue.
        await conn.commit()
    session = await db.get_session(session_id)
    if not session or session["status"] not in ("failed", "succeeded"):
        return None
    return await manager.take_up_again(session, note=note, wake_scheduler=False)


# The runner can report execution facts. Only queue admission assigns a worker,
# and the core remains the authority for inference pins and repository grants.
_PATCH_FIELDS = {
    "session_id",
    "model",
    "egress_token_hash",
    "environment_notes",
    "push_repo_slug",
    "checks_sha",
    "checks_watch",
}
_TRANSITION_FIELDS = {
    "session_id",
    "target",
    "expected_status",
    "capacity_reason",
    "container_id",
    "branch_name",
    "started_at",
    "finished_at",
    "exit_code",
    "error",
    "tokens_in",
    "tokens_out",
    "cost_usd",
    "pr_url",
}


@lru_cache(maxsize=64)
def _handler(name):
    return validate_call(worker_rpc.handlers[name])


async def _execute(connection, worker_id: str, name: str, arguments: dict):
    if name == "claim_session":
        await worker_auth.require_ready(worker_id)
    elif arguments.get("session_id") is not None:
        owns = await connection.scalar(
            text("SELECT 1 FROM agent_sessions WHERE id = :id AND worker_id = :worker"),
            {"id": int(arguments["session_id"]), "worker": worker_id},
        )
        if not owns:
            raise HTTPException(404, "Session is not assigned to this worker")
    if name == "set_agent_inference_grant" and not await inference_settings.assigned_pin_permitted(
        int(arguments["session_id"])
    ):
        return False
    if "workspace_id" in arguments:
        owns = await connection.scalar(
            text("SELECT 1 FROM agent_sessions WHERE workspace_id = :id AND worker_id = :worker LIMIT 1"),
            {"id": int(arguments["workspace_id"]), "worker": worker_id},
        )
        if not owns:
            raise HTTPException(404, "Workspace is not assigned to this worker")
    if name == "update_session" and arguments.keys() - _PATCH_FIELDS:
        raise HTTPException(422, "Unsupported session update")
    if name == "transition_session":
        if arguments.keys() - _TRANSITION_FIELDS:
            raise HTTPException(422, "Unsupported session transition field")
        for key in ("started_at", "finished_at"):
            if key in arguments:
                arguments[key] = datetime.fromisoformat(arguments[key])
    return jsonable_encoder(await _handler(name)(**arguments))


async def _write(connection, worker_id, name, arguments):
    try:
        request_id = UUID(arguments.pop("_request_id"))
        issued_at = int(arguments.pop("_issued_at"))
    except (ValueError, KeyError, TypeError, AttributeError) as exc:
        raise HTTPException(422, "A write requires its request ID and UTC issue time") from exc
    # A worker may lose a reply immediately after commit. Serialize duplicate
    # requests and bind the receipt to both the operation and its exact body.
    params = {"worker": worker_id, "id": request_id}
    await connection.execute(
        text("SELECT pg_advisory_xact_lock(hashtextextended(:key, 0))"),
        {"key": f"agent-worker/{worker_id}/{request_id}"},
    )
    saved = (
        (
            await connection.execute(
                text("""
        SELECT request_digest, result FROM agent_worker_receipts WHERE worker_id = :worker AND request_id = :id
    """),
                params,
            )
        )
        .mappings()
        .first()
    )
    encoded = json.dumps([name, issued_at, arguments], sort_keys=True, separators=(",", ":"), allow_nan=False)
    digest = hashlib.sha256(encoded.encode()).hexdigest()
    if saved is not None:
        if saved["request_digest"] != digest:
            raise HTTPException(409, "Request ID already belongs to a different operation")
        return saved["result"]
    now = time.time()
    if issued_at <= now - 86400:
        raise HTTPException(409, "Worker write expired", headers={worker_rpc.ERROR_HEADER: worker_rpc.EXPIRED_WRITE})
    if issued_at > now + 300:
        raise HTTPException(409, "Worker request is in the future")
    result = await _execute(connection, worker_id, name, arguments)
    await connection.execute(
        text("""
        INSERT INTO agent_worker_receipts (worker_id, request_id, request_digest, result)
        VALUES (:worker, :id, :digest, CAST(:result AS jsonb))
    """),
        {**params, "digest": digest, "result": json.dumps(result)},
    )
    # Amortize cleanup. By deletion time every valid replay of these IDs has expired.
    if request_id.int % 256 == 0:
        await connection.execute(text("DELETE FROM agent_worker_receipts WHERE created_at < now() - interval '2 days'"))
    return result


@router.post("/store/{operation}")
async def store(operation: str, arguments: dict = Body(...), worker_id: str = Depends(worker_auth.require_worker)):
    if operation not in worker_rpc.handlers:
        raise HTTPException(404, "Unknown worker operation")
    async with db.engine().begin() as connection:
        factory = async_sessionmaker(connection, expire_on_commit=False, join_transaction_mode="create_savepoint")
        transaction = db.worker_transaction.set(factory)
        identity = db.worker_identity.set(worker_id)
        try:
            if operation in worker_rpc.writes:
                return await _write(connection, worker_id, operation, arguments)
            return await _execute(connection, worker_id, operation, arguments)
        except (ValidationError, TypeError, ValueError, OverflowError) as exc:
            # Validation errors include input values; some operations carry credentials.
            raise HTTPException(422, "Invalid worker operation arguments") from exc
        finally:
            db.worker_identity.reset(identity)
            db.worker_transaction.reset(transaction)
