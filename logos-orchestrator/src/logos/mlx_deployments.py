"""Relay open deployment orders to native MLX workers on their existing socket."""

from __future__ import annotations

import asyncio
import logging
import os
from typing import TYPE_CHECKING

import httpx

from logos.dbutils.dbmanager import DBManager
from logos.dbutils.types import normalize_provider_type
from logos.logosnode_registry import LogosNodeCommandRejectedError

if TYPE_CHECKING:
    from logos.logosnode_registry import LogosNodeRuntimeRegistry

logger = logging.getLogger(__name__)

UPDATE_MLX_ACTION = "update_mlx"


def _worker_key(provider_id: int) -> str | None:
    with DBManager() as db:
        provider = db.get_provider(provider_id)
        if provider and normalize_provider_type(provider["provider_type"]) == "logosnode":
            return provider["api_key"]
    return None


async def relay_mlx_orders(registry: LogosNodeRuntimeRegistry, provider_id: int) -> None:
    """Poll as this worker while connected. Only the Mac can accept and report an order."""
    url = os.getenv("LOGOS_WEBSERVICE_URL", "").rstrip("/")
    if not url:
        return
    async with httpx.AsyncClient(base_url=url, timeout=40, trust_env=False) as client:
        while registry.supports_action(provider_id, UPDATE_MLX_ACTION):
            try:
                key = await asyncio.to_thread(_worker_key, provider_id)
                if not key:
                    return
                headers = {"Authorization": f"Bearer {key}"}
                snapshot = registry.peek_runtime_snapshot(provider_id) or {}
                version = (snapshot.get("runtime") or {}).get("version_checksum")
                poll = {"kind": "worker", "wait_s": 25, "native_mlx": True}
                if isinstance(version, str) and version:
                    poll["version"] = version
                response = await client.post(
                    "/deployments/deployer/poll",
                    headers=headers,
                    json=poll,
                )
                response.raise_for_status()
                for order in response.json()["orders"]:
                    if order.get("kind") != "worker":
                        continue
                    # Only wake the updater. It fetches the actual order with its own key, so a stale
                    # command cannot install a tag or start a step that Logos has since cancelled.
                    try:
                        await registry.send_command(provider_id, UPDATE_MLX_ACTION)
                    except LogosNodeCommandRejectedError:
                        # Some nodes can reach only the orchestrator. Close the step here if the
                        # worker explicitly refused it, never on a lost command response.
                        refusal = {
                            "id": order["id"],
                            "rejected": "The Mac could not reach the deployment API or start the updater. "
                            "The worker was left running.",
                        }
                        result = await client.post(
                            "/deployments/deployer/report",
                            headers=headers,
                            json={"kind": "worker", "deployments": [refusal]},
                        )
                        result.raise_for_status()
                    break
            except Exception:
                # The core itself restarts during a deployment. Leave the order open for redelivery.
                logger.warning("Could not relay MLX deployment orders for provider %s", provider_id, exc_info=True)
            # An open order is returned immediately until the updater sends its first report.
            await asyncio.sleep(5)
