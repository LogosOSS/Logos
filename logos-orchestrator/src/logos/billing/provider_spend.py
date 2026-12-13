"""Ask the inference gateway for admission only when a scheduled request selects a cloud provider."""

import os
from contextlib import asynccontextmanager
from urllib.parse import urlsplit

import httpx
from fastapi import HTTPException

_client: httpx.AsyncClient | None = None


@asynccontextmanager
async def admission_client():
    """Keep connections reusable without creating a background task or making startup requests."""
    global _client
    async with httpx.AsyncClient(timeout=2, follow_redirects=False, trust_env=False) as client:
        _client = client
        try:
            yield
        finally:
            _client = None


async def check(provider_id: int) -> None:
    unavailable = "Provider monthly spend limit is unavailable"
    if type(provider_id) is not int or not 0 < provider_id < 2**31 or _client is None:
        raise HTTPException(503, unavailable)
    secret = os.getenv("LOGOS_INTERNAL_SECRET", "")
    base = os.getenv("LOGOS_INFERENCE_GATEWAY_URL", "").rstrip("/")
    try:
        url = urlsplit(base)
        if (
            url.scheme not in {"http", "https"}
            or not url.hostname
            or url.username is not None
            or url.query
            or url.fragment
        ):
            raise ValueError("Invalid gateway URL")
        if not secret.strip():
            raise ValueError("Missing gateway credential")
        response = await _client.get(
            f"{base}/internal/provider-spend/status",
            params={"provider_id": provider_id},
            headers={"Authorization": f"Bearer {secret}"},
        )
    except (httpx.HTTPError, ValueError):
        raise HTTPException(503, unavailable) from None
    if response.status_code == 402:
        raise HTTPException(402, "Provider monthly spend limit reached")
    if response.status_code != 204:
        raise HTTPException(503, unavailable)
