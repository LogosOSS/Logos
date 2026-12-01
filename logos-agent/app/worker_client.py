"""Authenticated outbound transport from the dedicated runner and its sidecars."""

from __future__ import annotations

import asyncio
import os
import ssl
from contextlib import asynccontextmanager
from pathlib import Path
from urllib.parse import urlsplit

import httpx

from . import worker_rpc


def core_url() -> str:
    value = os.environ["LOGOS_AGENT_CORE_URL"].rstrip("/")
    parsed = urlsplit(value)
    if (
        parsed.scheme != "https"
        or not parsed.hostname
        or parsed.username is not None
        or parsed.password is not None
        or parsed.query
        or parsed.fragment
    ):
        raise ValueError("LOGOS_AGENT_CORE_URL must be an HTTPS URL for the agent API")
    return value


def url(path: str) -> str:
    return f"{core_url()}/worker/v1/{path.lstrip('/')}"


def ssl_context() -> ssl.SSLContext:
    return ssl.create_default_context(cafile=os.environ.get("SSL_CERT_FILE"))


def headers() -> dict[str, str]:
    from .worker_runtime import installation_id

    key = Path(os.environ["LOGOS_AGENT_WORKER_KEY_FILE"]).read_text().strip()
    if len(key) < 32 or not key.isascii() or not key.isprintable():
        raise ValueError("The agent worker key must contain at least 32 printable ASCII characters")
    return {
        "Authorization": f"Bearer {key}",
        "X-Logos-Environment": os.environ["LOGOS_AGENT_ENVIRONMENT"],
        "X-Logos-Worker": os.environ["LOGOS_AGENT_WORKER_ID"],
        "X-Logos-Installation": str(installation_id()),
    }


# Only the long-running runner installs this pool. The model and egress
# sidecars reject failed authentication immediately on their own requests.
_runner_http: httpx.AsyncClient | None = None
_next_contact: asyncio.Event | None = None
_reconcile: asyncio.Event | None = None


@asynccontextmanager
async def runner_connection():
    global _runner_http, _next_contact, _reconcile
    async with httpx.AsyncClient(verify=ssl_context(), trust_env=False, timeout=30) as client:
        _runner_http = client
        _next_contact = asyncio.Event()
        _reconcile = asyncio.Event()
        try:
            yield _reconcile
        finally:
            _runner_http = None
            _next_contact = None
            _reconcile = None


async def post(path: str, payload: dict):
    global _next_contact
    if _runner_http is None:
        async with httpx.AsyncClient(verify=ssl_context(), trust_env=False, timeout=30) as client:
            response = await client.post(url(path), json=payload, headers=headers())
            response.raise_for_status()
            return response.json()

    while True:
        contact = _next_contact
        response = await _runner_http.post(url(path), json=payload, headers=headers())
        if path.startswith("store/") and response.status_code == 401:
            # Keep the existing supervisor and write receipt alive during key
            # rotation. Only an authenticated heartbeat releases the request.
            await contact.wait()
            continue
        if (
            path.startswith("store/")
            and response.status_code == 409
            and _reconcile is not None
            and response.headers.get(worker_rpc.ERROR_HEADER) == worker_rpc.EXPIRED_WRITE
        ):
            # The core has no receipt. Recovery inspects labels and the
            # persisted owner before deciding how far this job progressed.
            _reconcile.set()
            raise asyncio.CancelledError
        response.raise_for_status()
        if path == "heartbeat":
            _next_contact = asyncio.Event()
            contact.set()
        return response.json()
