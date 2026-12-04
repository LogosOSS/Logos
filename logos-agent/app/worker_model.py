"""Forward authenticated worker model requests to the matching core gateway socket."""

from __future__ import annotations

import asyncio
import hashlib
import ipaddress
import os
import re
import sys
from typing import Literal

import httpx
from fastapi import APIRouter, Depends, HTTPException, Request
from fastapi.responses import StreamingResponse
from pydantic import BaseModel

from . import capacity, upstream
from .config import settings
from .worker_auth import require_worker

_MODE = Literal["local", "cloud"]
_METHODS = ["GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"]
_MODEL_PATH = re.compile(r"[A-Za-z0-9_~-][A-Za-z0-9._~-]*(/[A-Za-z0-9_~-][A-Za-z0-9._~-]*)*")
_SESSION_GRANT = re.compile(r"Bearer [A-Za-z0-9_-]{43}")
_REQUEST_HEADERS = ("accept", "content-type", "anthropic-version", "anthropic-beta")
_RESPONSE_HEADERS = ("content-type", "content-encoding", "cache-control", "retry-after", "request-id")
_STREAM_TIMEOUT = httpx.Timeout(1800, connect=5, pool=10)
core_router = APIRouter()


def _allow(mode: _MODE, path: str, method: str) -> None:
    if not _MODEL_PATH.fullmatch(path) or (mode == "cloud" and (path != "messages" or method != "POST")):
        raise HTTPException(404)


def _grant(request: Request, header: str) -> str:
    values = request.headers.getlist(header)
    if len(values) != 1 or not _SESSION_GRANT.fullmatch(values[0]):
        raise HTTPException(403, "Invalid session model grant")
    return values[0]


def _address(worker_id: str, address: str) -> str:
    try:
        packed = ipaddress.ip_address(address).packed
    except ValueError:
        raise HTTPException(400, "Invalid session address") from None
    # The gateway tags requests by IP. Separate Docker bridges on different
    # workers can allocate the same address. Give each (worker, IP) its own
    # deterministic IPv6 tag on the core, including for cancel/reconnect.
    digest = hashlib.sha256(worker_id.encode() + b"\0" + packed).digest()
    return str(ipaddress.IPv6Address(digest[:16]))


class _RelayResponse(StreamingResponse):
    def __init__(self, client: httpx.AsyncClient, response: httpx.Response):
        self.client = client
        self.response = response
        super().__init__(
            response.aiter_raw(),
            status_code=response.status_code,
            headers={k: response.headers[k] for k in _RESPONSE_HEADERS if k in response.headers},
        )

    async def __call__(self, scope, receive, send):
        # Also release the upstream slot if the peer disconnects before the
        # first response chunk or while Starlette is writing to its socket.
        try:
            await super().__call__(scope, receive, send)
        finally:
            await self.response.aclose()
            await self.client.aclose()


async def _forward(request: Request, mode: _MODE, path: str, headers: dict[str, str]):
    for name in _REQUEST_HEADERS:
        if name in request.headers:
            headers[name] = request.headers[name]
    client = httpx.AsyncClient(
        transport=httpx.AsyncHTTPTransport(uds=f"/run/logos-agent-{mode}/gateway.sock"),
        timeout=_STREAM_TIMEOUT,
        trust_env=False,
    )
    body_sent = asyncio.Event()

    async def body():
        async for chunk in request.stream():
            yield chunk
        body_sent.set()

    async def disconnected():
        # A model can wait for capacity before sending HTTP response headers.
        # After the upload there is just one consumer left for ASGI events.
        await body_sent.wait()
        while (await request.receive())["type"] != "http.disconnect":
            pass

    content = None
    if request.method in {"GET", "HEAD"}:
        body_sent.set()
    else:
        content = body()
    req = client.build_request(
        request.method,
        f"http://localhost/v1/{path}",
        params=request.query_params.multi_items(),
        headers=headers,
        content=content,
    )
    pending = asyncio.create_task(client.send(req, stream=True))
    peer = asyncio.create_task(disconnected())
    try:
        completed, _ = await asyncio.wait({pending, peer}, return_when=asyncio.FIRST_COMPLETED)
        if peer in completed:
            raise HTTPException(499, "Model client disconnected")
        return _RelayResponse(client, pending.result())
    except httpx.HTTPError:
        await client.aclose()
        raise HTTPException(502, "Model gateway unavailable") from None
    except BaseException:
        await client.aclose()
        raise
    finally:
        for task in (pending, peer):
            if not task.done():
                task.cancel()
        await asyncio.gather(pending, peer, return_exceptions=True)


async def forward_model(mode: _MODE, path: str, request: Request, worker_id: str = Depends(require_worker)):
    _allow(mode, path, request.method)
    if not settings.internal_secret:
        raise HTTPException(503, "Core model gateway is not configured")
    headers = {
        "X-Logos-Worker-Address": _address(worker_id, request.headers.get("X-Logos-Worker-Address", "")),
        "X-Logos-Worker-Proof": "Bearer " + settings.internal_secret,
    }
    if mode == "cloud":
        headers["Authorization"] = _grant(request, "x-logos-session-grant")
    return await _forward(request, mode, path, headers)


for method in _METHODS:
    core_router.add_api_route(
        "/model/{mode}/v1/{path:path}", forward_model, methods=[method], name=f"worker_model_{method.lower()}"
    )


class CancelModel(BaseModel):
    address: str


@core_router.post("/model/cancel")
async def cancel_model(body: CancelModel, worker_id: str = Depends(require_worker)):
    return {"cancelled": await upstream.cancel_client_requests(_address(worker_id, body.address))}


@core_router.post("/capacity/snapshot")
async def scheduler_snapshot(_: str = Depends(require_worker)):
    result = await capacity.read_load()
    if result.snapshot is None:
        raise HTTPException(503, "Scheduler snapshot unavailable")
    return result.snapshot


if __name__ == "__main__":
    # Installed worker Compose files may still select the relay through its original module.
    match sys.argv[1:]:
        case ["local"]:
            os.execl("/usr/local/bin/logos-model-relay", "logos-model-relay", "local")
        case ["cloud"]:
            os.execl("/usr/local/bin/logos-model-relay", "logos-model-relay", "cloud")
        case _:
            raise SystemExit("usage: python -m app.worker_model {local|cloud}")
