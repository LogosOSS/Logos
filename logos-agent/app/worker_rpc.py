"""Named application operations shared by the core and its dedicated runner."""

from __future__ import annotations

import asyncio
import inspect
import logging
import time
from datetime import datetime
from functools import wraps
from typing import Any, Callable
from uuid import uuid4

import httpx
from fastapi.encoders import jsonable_encoder

logger = logging.getLogger(__name__)

# Only an expired, unacknowledged write requires adoption from durable state.
ERROR_HEADER = "X-Logos-Worker-Error"
EXPIRED_WRITE = "expired-write"

handlers: dict[str, Callable] = {}
writes: set[str] = set()
enabled = False

# Store rows have untyped values. Preserve the datetime columns used by runner
# recovery and scheduling without interpreting strings inside user documents.
_ROW_TIMESTAMPS = {
    "created_at",
    "updated_at",
    "started_at",
    "finished_at",
    "deployed_at",
    "archived_at",
    "progress_reported_at",
    "active_since",
    "paused_since",
    "reply_posted_at",
    "last_used_at",
}


def _row_dates(row: Any):
    if isinstance(row, dict):
        for key in _ROW_TIMESTAMPS.intersection(row):
            if isinstance(row[key], str):
                row[key] = datetime.fromisoformat(row[key])
    return row


async def call(name: str, arguments: dict):
    from . import worker_client

    arguments = jsonable_encoder(arguments)
    if name in writes:
        arguments["_request_id"] = str(uuid4())
        arguments["_issued_at"] = int(time.time())
    delay = 1
    while True:
        try:
            result = await worker_client.post(f"store/{name}", arguments)
            return [_row_dates(row) for row in result] if isinstance(result, list) else _row_dates(result)
        except httpx.HTTPStatusError as exc:
            if exc.response.status_code < 500 and exc.response.status_code not in (408, 429):
                raise
        except httpx.TransportError:
            pass
        if delay == 1:
            logger.warning("Lost core reply for %s; retrying the same request", name)
        await asyncio.sleep(delay)
        delay = min(delay * 2, 10)


def read(function):
    name = function.__name__
    handlers[name] = function
    signature = inspect.signature(function)

    @wraps(function)
    async def dispatch(*args, **kwargs):
        if not enabled:
            return await function(*args, **kwargs)
        arguments = signature.bind(*args, **kwargs).arguments
        for parameter in signature.parameters.values():
            if parameter.kind == inspect.Parameter.VAR_KEYWORD:
                arguments.update(arguments.pop(parameter.name, {}))
        return await call(name, arguments)

    return dispatch


def write(function):
    writes.add(function.__name__)
    return read(function)
