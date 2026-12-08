"""Keep a client connection alive while an SSE response waits for upstream events."""

import asyncio
import json
from contextlib import aclosing, suppress
from typing import Any

from fastapi import HTTPException
from fastapi.responses import Response, StreamingResponse

from logos.anthropic_compat import is_messages_path, translate_error
from logos.anthropic_compat.common import sse
from logos.asyncio_tasks import cancel_and_collect
from logos.auth import AuthContext
from logos.errors import UpstreamStreamError, coerce_upstream_error
from logos.request_content import is_audio_upload_path, is_whisper_payload, payload_requests_streaming

KEEPALIVE = b": keepalive\n\n"
_END = object()


def supports_keepalive(body: dict, path: str, auth: AuthContext, deployments) -> bool:
    """Commit SSE early only for a named, streaming model whose deployments support it."""
    if not body.get("model") or not payload_requests_streaming(body):
        return False
    if is_whisper_payload(body) or is_audio_upload_path(path):
        return False
    resolved = getattr(auth, "resolved_proxy_model", None)
    model_name = resolved[1] if isinstance(resolved, (tuple, list)) else resolved
    if "whisper" in str(model_name or "").lower():
        return False
    # Match the routing decision before checking the wire format. A local HTTP
    # deployment may return NDJSON, even if other deployments stream SSE.
    candidates = deployments or ()
    requested = str(body["model"]).strip()
    if requested and candidates:
        model_id = resolved[0] if isinstance(resolved, (tuple, list)) and resolved else None
        by_id = [d for d in candidates if d.get("model_id") == model_id] if model_id is not None else []
        candidates = by_id or [d for d in candidates if str(d.get("model_name") or "") == requested] or candidates
    return all(str(d.get("type") or "").lower() != "local" for d in candidates)


def _error_frames(path: str, status: int, body: Any) -> list[bytes]:
    _, openai_body = coerce_upstream_error(status, body)
    if is_messages_path(path):
        return [sse("error", translate_error(openai_body))]
    return [b"\n\n", f"data: {json.dumps(openai_body)}\n\n".encode(), b"data: [DONE]\n\n"]


def instream_error_frames(path: str, exc: Exception) -> list[bytes]:
    """Encode an execution error after the response headers have been sent."""
    if isinstance(exc, UpstreamStreamError):
        return _error_frames(path, exc.status_code, exc.body)
    if isinstance(exc, HTTPException):
        return _error_frames(path, exc.status_code, {"error": str(exc.detail)})
    return _error_frames(path, 500, {"error": str(exc)})


def instream_sync_frames(response: Response, path: str) -> list:
    """Carry a synchronous result or pre-stream failure in the committed response."""
    status = getattr(response, "status_code", 200)
    raw = getattr(response, "body", b"")
    if status == 200:
        return [raw] if raw else []
    try:
        body = json.loads(raw) if raw else {"error": "request failed"}
    except (ValueError, TypeError):
        body = {"error": raw.decode(errors="replace") if raw else "request failed"}
    return _error_frames(path, status, body)


async def _produce(iterator, queue: asyncio.Queue) -> None:
    try:
        async with aclosing(iterator):
            async for chunk in iterator:
                await queue.put(chunk)
        await queue.put(_END)
    except Exception as exc:
        with suppress(asyncio.CancelledError):
            await queue.put(exc)


def _event_end(buf: bytearray) -> int:
    lf = buf.find(b"\n\n")
    crlf = buf.find(b"\r\n\r\n")
    if crlf >= 0 and (lf < 0 or crlf < lf):
        return crlf + 4
    return lf + 2 if lf >= 0 else -1


async def keepalive_body(response: StreamingResponse, path: str, interval: float):
    """Yield upstream events intact, inserting keepalives only between complete events."""
    queue = asyncio.Queue(maxsize=1024)
    producer = asyncio.create_task(_produce(response.body_iterator, queue))
    pending = bytearray()
    try:
        # Scheduling finishes after the headers are committed. Benchmark clients
        # can still read the decision from a comment before the first event.
        names = ("x-logos-ettft-ms", "x-logos-ettft-tier", "x-logos-warmth-state")
        parts = [f"{name}={response.headers[name]}" for name in names if response.headers.get(name) is not None]
        if parts:
            yield (": logos-schedule " + " ".join(parts) + "\n\n").encode()
        while True:
            try:
                item = await asyncio.wait_for(queue.get(), timeout=interval)
            except TimeoutError:
                if not pending:
                    yield KEEPALIVE
                continue
            if item is _END:
                break
            if isinstance(item, Exception):
                for frame in instream_error_frames(path, item):
                    yield frame
                break
            if isinstance(item, (bytes, bytearray, memoryview)):
                pending.extend(item)
                while (end := _event_end(pending)) >= 0:
                    event = bytes(pending[:end])
                    del pending[:end]
                    yield event
            else:
                if pending:
                    yield bytes(pending)
                    pending.clear()
                yield item
        if pending:
            yield bytes(pending)
    finally:
        await cancel_and_collect(producer)
