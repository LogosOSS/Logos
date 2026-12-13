"""Resolve the environment's shared Agent inference selection for Nightly."""

import os
from dataclasses import dataclass
from typing import Literal

import httpx
from sqlalchemy import text

from logos.dbutils.dbmanager import DBManager

DEFAULT_LOCAL_MODEL = "Qwen/Qwen2.5-Coder-14B-Instruct-AWQ"


@dataclass(frozen=True)
class ProposerModel:
    mode: Literal["local", "cloud"]
    model: str


def selection() -> ProposerModel:
    """Use the explicit Agent default or the existing local Nightly default."""
    with DBManager() as db:
        row = db.session.execute(text("SELECT mode, model FROM agent_inference_settings WHERE id = 1")).one_or_none()
    if row is None or (row.mode == "local" and row.model is None):
        return ProposerModel("local", DEFAULT_LOCAL_MODEL)
    return ProposerModel(row.mode, row.model)


async def cloud_proposal(body: dict, *, timeout: float) -> str | None:
    """Let the gateway verify the live Agent pin and call its Logos provider."""
    base = os.getenv("LOGOS_INFERENCE_GATEWAY_URL", "").rstrip("/")
    secret = os.getenv("LOGOS_INTERNAL_SECRET", "")
    if not base or not secret:
        return None
    proposal = {
        "model": body["model"],
        "instructions": body["messages"][0]["content"],
        "context": body["messages"][1]["content"],
    }
    async with httpx.AsyncClient(timeout=timeout, follow_redirects=False) as client:
        response = await client.post(
            f"{base}/internal/nightly-proposal", json=proposal, headers={"Authorization": f"Bearer {secret}"}
        )
    response.raise_for_status()
    blocks = response.json()["content"]
    return "".join(block["text"] for block in blocks if block.get("type") == "text")
