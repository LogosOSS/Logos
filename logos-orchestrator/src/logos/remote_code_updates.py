"""Daily check for newer commits of models an admin approved to run custom code.

An approval pins the commit the admin reviewed, so the repository can move on without the worker running the new
code. Every morning the newest commit of each approved repository is compared with the pinned one. When a newer
commit exists, the Logos admins are told once per model and commit; they review it and approve it in the model
settings, or leave the pinned commit as it is. Nothing is ever loaded without that approval.
"""

from __future__ import annotations

import asyncio
import logging
from datetime import datetime, time, timedelta, timezone
from typing import Any, Awaitable, Callable, Optional
from urllib.parse import quote
from zoneinfo import ZoneInfo

import httpx

from logos.dbutils.dbmanager import DBManager
from logos.maintenance_window import MaintenanceWindow
from logos.model_names import is_safe_model_name
from logos.notifications import emit_notification, remote_code

logger = logging.getLogger(__name__)

CHECK_TIME = time(6)
_HUB_API = "https://huggingface.co/api/models/"
_HUB_TIMEOUT_S = 15


def seconds_until_next_check(now: datetime) -> float:
    """Seconds from ``now`` (timezone-aware) until the next 06:00 in the maintenance window's timezone.

    The difference is taken between instants: two times of one zone subtract by their clock readings, which is
    an hour off when a change between summer and winter time lies between them.
    """
    zone = ZoneInfo(MaintenanceWindow.from_env().timezone)
    now_utc = now.astimezone(timezone.utc)
    day = now.astimezone(zone).date()
    due = datetime.combine(day, CHECK_TIME, tzinfo=zone)
    if due.astimezone(timezone.utc) <= now_utc:
        due = datetime.combine(day + timedelta(days=1), CHECK_TIME, tzinfo=zone)
    return (due.astimezone(timezone.utc) - now_utc).total_seconds()


async def fetch_latest_commit(client: httpx.AsyncClient, model: str) -> Optional[str]:
    """The newest commit of a public repository on the Hub; None when it cannot be told (private, gone, offline)."""
    if not is_safe_model_name(model):
        return None
    try:
        response = await client.get(_HUB_API + quote(model, safe="/"), timeout=_HUB_TIMEOUT_S)
        if response.status_code != 200:
            return None
        sha = response.json().get("sha")
    except Exception:  # noqa: BLE001 - one unreachable repository must not stop the others
        logger.debug("Hub lookup failed for %s", model, exc_info=True)
        return None
    return sha if isinstance(sha, str) and remote_code.is_commit(sha) else None


def _approved_entries() -> list[dict[str, Any]]:
    """The stored configuration rows that carry the flag, with the commit each pins."""
    with DBManager() as db:
        rows = db.remote_code_entries()
    entries = []
    for row in rows:
        commit = remote_code.pinned_commit(row)
        if remote_code.entry_allows_remote_code(row) and commit:
            entries.append({**row, "commit": commit})
    return entries


def _rejected_commits(models: list[str]) -> dict[str, str]:
    """The commit an admin declined per model."""
    with DBManager() as db:
        return db.remote_code_rejections(models)


async def check_for_newer_commits(
    node_name: Callable[[int], str],
    latest_of: Callable[[str], Awaitable[Optional[str]]],
    emit: Callable[..., Awaitable[bool]] = emit_notification,
    entries: Optional[list[dict[str, Any]]] = None,
    rejected: Optional[dict[str, str]] = None,
) -> int:
    """Tell the Logos admins about each approved model whose repository has a newer commit; returns how many.

    One notice per model and newest commit: the event key repeats until the repository moves again, so a commit the
    admin left unapproved is not announced a second time. A commit an admin declined is not announced at all.
    """
    approved = entries if entries is not None else await asyncio.to_thread(_approved_entries)
    by_model: dict[str, list[dict[str, Any]]] = {}
    for entry in approved:
        by_model.setdefault(entry["model_name"], []).append(entry)
    declined = rejected if rejected is not None else await asyncio.to_thread(_rejected_commits, sorted(by_model))
    announced = 0
    for model in sorted(by_model):
        latest = await latest_of(model)
        if latest is not None and declined.get(model) == latest:
            continue
        stale = sorted(
            (e for e in by_model[model] if latest is not None and e["commit"] != latest), key=lambda e: e["provider_id"]
        )
        if not stale:
            continue
        first = stale[0]
        notification = remote_code.update_notification(
            first["provider_id"], node_name(first["provider_id"]), model, first["commit"], latest
        )
        if await emit(**notification, event_key=remote_code.update_event_key(model, latest)):
            announced += 1
    return announced


class RemoteCodeUpdateChecker:
    """Runs the check every day at 06:00 in the maintenance window's timezone."""

    def __init__(self, node_name: Callable[[int], str]) -> None:
        self._node_name = node_name
        self._task: Optional[asyncio.Task] = None

    async def start(self) -> None:
        self._task = asyncio.create_task(self._loop())

    async def stop(self) -> None:
        if self._task is not None:
            self._task.cancel()
            await asyncio.gather(self._task, return_exceptions=True)
            self._task = None

    async def _loop(self) -> None:
        while True:
            await asyncio.sleep(seconds_until_next_check(datetime.now(timezone.utc)))
            try:
                async with httpx.AsyncClient() as client:
                    count = await check_for_newer_commits(self._node_name, lambda m: fetch_latest_commit(client, m))
                logger.info("Checked approved custom code for newer commits: %d notice(s)", count)
            except asyncio.CancelledError:
                raise
            except Exception:  # noqa: BLE001 - a failed morning must not end the loop
                logger.warning("Check for newer commits of approved custom code failed", exc_info=True)
