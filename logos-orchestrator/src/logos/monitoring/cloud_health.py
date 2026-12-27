"""Cloud provider health as tracked by the inference gateway.

Cloud requests are relayed by the inference gateway, so only the gateway sees
whether they succeed. It keeps a per-provider state built from real relay
outcomes and from an unauthenticated probe of idle providers, and serves it on
its secret-gated ``/internal/cloud_health`` endpoint. This module reads that
endpoint for ``/health`` and ``/metrics``.
"""

import logging
import os
from dataclasses import dataclass
from urllib.parse import urlsplit

import httpx

logger = logging.getLogger("LogosLogger")

GATEWAY_TIMEOUT_S = 2.0


@dataclass(frozen=True)
class CloudProviderHealth:
    """State of one cloud provider: ``up``, ``down`` or ``unknown`` (no evidence yet)."""

    name: str
    state: str

    @property
    def down(self) -> bool:
        return self.state == "down"


def _gateway_base() -> str | None:
    base = os.getenv("LOGOS_INFERENCE_GATEWAY_URL", "").strip().rstrip("/")
    url = urlsplit(base)
    if url.scheme not in {"http", "https"} or not url.hostname or url.username is not None or url.query or url.fragment:
        return None
    return base


async def fetch_cloud_provider_health() -> list[CloudProviderHealth] | None:
    """Fetch the per-provider cloud health from the inference gateway.

    Returns:
        One entry per configured cloud provider, or ``None`` when the state is
        unavailable: no gateway URL or internal secret configured, the gateway
        unreachable within ``GATEWAY_TIMEOUT_S``, a non-200 answer, or a
        malformed body. Never raises.
    """
    base = _gateway_base()
    secret = os.getenv("LOGOS_INTERNAL_SECRET", "").strip()
    if base is None or not secret:
        return None
    try:
        async with httpx.AsyncClient(timeout=GATEWAY_TIMEOUT_S, follow_redirects=False, trust_env=False) as client:
            response = await client.get(
                f"{base}/internal/cloud_health",
                headers={"Authorization": f"Bearer {secret}"},
            )
        if response.status_code != 200:
            logger.warning("Inference gateway answered cloud health with HTTP %s", response.status_code)
            return None
        providers = response.json()["providers"]
        return [CloudProviderHealth(name=str(p["name"]), state=str(p["state"])) for p in providers]
    except (httpx.HTTPError, ValueError, KeyError, TypeError) as exc:
        logger.warning("Could not read cloud health from the inference gateway: %s", type(exc).__name__)
        return None
