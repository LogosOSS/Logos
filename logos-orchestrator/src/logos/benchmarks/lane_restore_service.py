"""Puts lanes back that a calibration stopped, beside normal operation.

Locked lanes are retried without limit; others get a few attempts. A lane
that does not return is reported to the admins once and stays listed.
"""

import asyncio
import logging
from datetime import UTC, datetime
from typing import Any, Awaitable, Callable

from logos.benchmarks import lane_displacements as journal
from logos.benchmarks import nightly_store
from logos.benchmarks.lane_restorer import LaneRestorer
from logos.benchmarks.reservations import benchmark_reservations
from logos.capacity.lane_restore import observed_lanes
from logos.notifications import emit_notification

logger = logging.getLogger(__name__)

MAX_ATTEMPTS = 3
RETRY_DELAY_S = 120.0
MAX_LOCKED_DELAY_S = 900.0
NOTIFICATION_TYPE = "lane_restore_failed"
_SERVING = {"loaded", "running", "sleeping"}


class LaneRestoreService:
    def __init__(self, registry, planner, *, notify: Callable[..., Awaitable[bool]] = emit_notification):
        self.registry = registry
        self.planner = planner
        self.notify = notify
        self._tasks: dict[int, asyncio.Task] = {}
        self._reserved: dict[int, set[int]] = {}

    # ------------------------------------------------------------------
    # Journal
    # ------------------------------------------------------------------

    def journal_lanes(self, provider_id: int, reason: str = "calibration") -> int:
        """Journal the worker's vLLM lanes before the run starts."""
        snapshot = self.registry.peek_runtime_snapshot(provider_id) or {}
        lanes = (snapshot.get("runtime") or {}).get("lanes") or []
        entries = {
            lane_id: entry for lane_id, entry in observed_lanes(lanes).items() if entry["lane_config"].get("vllm", True)
        }
        journal.record(provider_id, entries, reason)
        self._reserve(provider_id, entries)
        return len(entries)

    def forget(self, provider_id: int, lane_id: str | None = None) -> None:
        """An operator unloads the lane on purpose: it is not put back."""
        journal.forget(provider_id, lane_id)
        self._release(provider_id, lane_id)

    def reserved_gpus(self) -> dict[int, set[int]]:
        """GPUs of locked lanes still to come back; the planner skips them."""
        return {pid: set(gpus) for pid, gpus in self._reserved.items() if gpus}

    # ------------------------------------------------------------------
    # Restore
    # ------------------------------------------------------------------

    async def kick(self) -> None:
        """Start a restore task per worker that has journaled lanes."""
        rows = await asyncio.to_thread(journal.rows)
        self._reserved = {}
        for row in rows:
            if self._locked(row):
                self._reserve(row["provider_id"], {row["lane_id"]: {"lane_config": row["lane_config"]}})
        for provider_id in sorted({row["provider_id"] for row in rows}):
            task = self._tasks.get(provider_id)
            if task is not None and not task.done():
                continue
            self._tasks[provider_id] = asyncio.create_task(
                self._restore_worker(provider_id), name=f"lane-restore-{provider_id}"
            )

    async def retry(self, provider_id: int, lane_id: str) -> bool:
        return await asyncio.to_thread(journal.retry, provider_id, lane_id)

    async def dismiss(self, provider_id: int, lane_id: str) -> int:
        removed = await asyncio.to_thread(journal.forget, provider_id, lane_id)
        self._release(provider_id, lane_id)
        return removed

    async def status(self) -> list[dict[str, Any]]:
        """The lanes still to come back, for the maintenance panel."""
        rows = await asyncio.to_thread(journal.rows)
        return [
            {
                "provider_id": row["provider_id"],
                "provider_name": row.get("provider_name"),
                "lane_id": row["lane_id"],
                "model_name": row["model_name"],
                "gpu_devices": (row["lane_config"] or {}).get("gpu_devices") or "",
                "reason": row["reason"],
                "locked": self._locked(row),
                "sleeping": bool(row["sleeping"]),
                "status": row["status"],
                "attempts": row["attempts"],
                "last_error": row.get("last_error"),
                "since": row["displaced_at"],
                "age_s": int(float(row.get("age_s") or 0)),
            }
            for row in rows
        ]

    async def _restore_worker(self, provider_id: int) -> None:
        try:
            rows = await asyncio.to_thread(journal.rows, provider_id)
            if not self._worker_ready(provider_id):
                return
            snapshot = self.registry.peek_runtime_snapshot(provider_id) or {}
            present = {
                str(lane.get("lane_id")): lane
                for lane in (snapshot.get("runtime") or {}).get("lanes") or []
                if isinstance(lane, dict)
            }
            # Locked lanes first: they hold the GPUs the others would take.
            for row in sorted(rows, key=lambda item: not self._locked(item)):
                await self._notify_if_due(row)
                await self._restore_lane(provider_id, row, present.get(row["lane_id"]))
        except asyncio.CancelledError:
            raise
        except Exception:
            logger.exception("Lane restore failed on provider=%s", provider_id)

    def _worker_ready(self, provider_id: int) -> bool:
        registry = self.registry
        return (
            registry.is_provider_online(provider_id)
            and registry.has_received_first_status(provider_id)
            and not registry.is_calibrating(provider_id)
            and not registry.is_cordoned(provider_id)
            and not any(c["provider_id"] == provider_id for c in nightly_store.calibration_claims())
        )

    async def _restore_lane(self, provider_id: int, row: dict, lane: dict | None) -> None:
        lane_id, config = row["lane_id"], row["lane_config"]
        if lane is not None:
            if lane.get("transition") is None and lane.get("runtime_state") in _SERVING:
                await self.dismiss(provider_id, lane_id)  # never stopped, or already back
            return
        if not row["due"] or (row["status"] == "failed" and not self._locked(row)):
            return
        if benchmark_reservations.is_nightly_reserved(provider_id, str(config["model"])):
            return
        restorer = LaneRestorer(self.registry)
        try:
            await restorer.add_lane(provider_id, config)
            if row["sleeping"]:
                await restorer.sleep_lane(provider_id, config)
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001 - every failure is journaled and retried or reported
            await self._record_failure(provider_id, row, exc)
            return
        await self.dismiss(provider_id, lane_id)
        logger.info("Restored lane %s on provider=%s after %s", lane_id, provider_id, row["reason"])

    async def _record_failure(self, provider_id: int, row: dict, exc: Exception) -> None:
        attempts = row["attempts"] + 1
        locked = self._locked(row)
        gave_up = not locked and attempts >= MAX_ATTEMPTS
        delay = min(RETRY_DELAY_S * 2 ** (attempts - 1), MAX_LOCKED_DELAY_S) if locked else RETRY_DELAY_S
        error = str(exc) or type(exc).__name__
        logger.warning(
            "Restoring lane %s on provider=%s failed (attempt %d): %s", row["lane_id"], provider_id, attempts, error
        )
        await asyncio.to_thread(journal.mark_failed, provider_id, row["lane_id"], error, delay, gave_up=gave_up)
        row.update(attempts=attempts, last_error=error, status="failed" if gave_up else "pending")
        await self._notify_if_due(row)

    # ------------------------------------------------------------------
    # Notification
    # ------------------------------------------------------------------

    async def _notify_if_due(self, row: dict) -> None:
        """Tell the admins once; tried again until the inbox takes it."""
        if row.get("notified_at") is not None or row["attempts"] < 1:
            return
        if not self._locked(row) and row["status"] != "failed":
            return
        worker = (
            row.get("provider_name") or self.planner._facade.get_provider_name(row["provider_id"]) or row["provider_id"]
        )
        locked = self._locked(row)
        title = f"Lane {row['lane_id']} did not come back on {worker}"
        body = (
            f"{row['model_name']} was stopped by a {row['reason']} run and could not be loaded again"
            f"{'; it is locked, so Logos keeps trying' if locked else ''}. {(row.get('last_error') or '')[:200]}"
        ).strip()
        payload = {
            "provider_id": row["provider_id"],
            "provider_name": worker,
            "lane_id": row["lane_id"],
            "model_name": row["model_name"],
            "gpu_devices": (row["lane_config"] or {}).get("gpu_devices") or "",
            "reason": row["reason"],
            "locked": locked,
            "attempts": row["attempts"],
            "last_error": row.get("last_error"),
        }
        key = f"lane-restore-failed:{row['provider_id']}:{row['lane_id']}:{row['displaced_at'].isoformat()}"
        delivered = await self.notify(
            NOTIFICATION_TYPE, title, body, payload, [{"kind": "role", "role": "logos_admin"}], event_key=key
        )
        if delivered:
            await asyncio.to_thread(journal.mark_notified, row["provider_id"], row["lane_id"])
            row["notified_at"] = datetime.now(UTC)

    # ------------------------------------------------------------------
    # Helpers
    # ------------------------------------------------------------------

    def _locked(self, row: dict) -> bool:
        pid, lane_id = int(row["provider_id"]), row["lane_id"]
        return self.planner.is_lane_locked(pid, lane_id) or self.planner.is_worker_locked(pid)

    def _reserve(self, provider_id: int, entries: dict[str, dict]) -> None:
        for lane_id, entry in entries.items():
            if not (self.planner.is_lane_locked(provider_id, lane_id) or self.planner.is_worker_locked(provider_id)):
                continue
            self._reserved.setdefault(provider_id, set()).update(self._gpus(provider_id, entry["lane_config"]))

    def _release(self, provider_id: int, lane_id: str | None) -> None:
        # The next kick recomputes this from the journal.
        if lane_id is None or provider_id in self._reserved:
            self._reserved.pop(provider_id, None)

    def _gpus(self, provider_id: int, lane_config: dict) -> set[int]:
        raw = str(lane_config.get("gpu_devices") or "").replace(" ", "")
        if raw and raw.lower() not in {"all", "none"}:
            return {int(part) for part in raw.split(",") if part.isdigit()}
        # No fixed GPUs: the lane may land on any of them.
        runtime = (self.registry.peek_runtime_snapshot(provider_id) or {}).get("runtime") or {}
        devices = (runtime.get("devices") or {}).get("devices") or []
        indices = set()
        for device in devices:
            try:
                indices.add(int((device.get("extra") or {}).get("index")))
            except (AttributeError, TypeError, ValueError):
                continue
        return indices
