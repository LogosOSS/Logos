"""Puts locked lanes back that a calibration stopped, beside normal operation.

Only a lane an operator locked, or a lane of a locked worker, is journaled and
loaded again; every other lane stays off. It is retried without limit. A lane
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
from logos.notifications import emit_notification, resolve_notification

logger = logging.getLogger(__name__)

RETRY_DELAY_S = 120.0
MAX_LOCKED_DELAY_S = 900.0
# Doubling past this changes nothing: the delay is capped long before.
_MAX_BACKOFF_EXPONENT = 16
NOTIFICATION_TYPE = "lane_restore_failed"
_SERVING = {"loaded", "running", "sleeping"}
# A lane in these states is on its way or waiting for the planner.
_WAITING = {"starting", "cold"}


# Lanes the worker is waking or putting to sleep are journaled with the state
# the transition ends in: calibration waits for it and then removes the lane.
_SETTLING_SLEEP = {"waking": False, "falling_asleep": True}


class _Dismissed(Exception):
    """An operator dismissed the lane: no later command may go out for it."""


class LaneRestoreService:
    def __init__(
        self,
        registry,
        planner,
        *,
        notify: Callable[..., Awaitable[bool]] = emit_notification,
        resolve: Callable[[str], Awaitable[bool]] = resolve_notification,
    ):
        self.registry = registry
        self.planner = planner
        self.notify = notify
        self.resolve = resolve
        self._tasks: dict[int, asyncio.Task] = {}
        # GPUs of the locked lanes still to come back, by worker and lane.
        self._reserved: dict[int, dict[str, set[int]]] = {}
        # Lanes an operator dismissed. A restore step that already holds the
        # lane's row stops at its next dispatch; a new journal entry clears it.
        self._dismissed: set[tuple[int, str]] = set()

    # ------------------------------------------------------------------
    # Journal
    # ------------------------------------------------------------------

    def journal_lanes(self, provider_id: int, reason: str = "calibration") -> int:
        """Journal the worker's locked vLLM lanes before the run starts."""
        snapshot = self.registry.peek_runtime_snapshot(provider_id) or {}
        lanes = (snapshot.get("runtime") or {}).get("lanes") or []
        entries = {
            lane_id: entry
            for lane_id, entry in observed_lanes([self._settled(lane) for lane in lanes]).items()
            if entry["lane_config"].get("vllm", True) and self._locked_lane(provider_id, lane_id)
        }
        journal.record(provider_id, entries, reason)
        self._dismissed.difference_update((provider_id, lane_id) for lane_id in entries)
        self._reserve(provider_id, entries)
        return len(entries)

    @staticmethod
    def _settled(lane: Any) -> Any:
        """A lane in a wake or sleep transition, as it will be once that ends."""
        if not isinstance(lane, dict) or lane.get("transition") not in _SETTLING_SLEEP:
            return lane
        asleep = _SETTLING_SLEEP[lane["transition"]]
        return {
            **lane,
            "transition": None,
            "runtime_state": "sleeping" if asleep else "loaded",
            "sleep_state": "sleeping" if asleep else "awake",
        }

    async def forget(self, provider_id: int, lane_id: str | None = None) -> None:
        """An operator unloads the lane on purpose: it is not put back.

        A restore step that already holds the lane's row stops at its next dispatch.
        The unload is not held up by an inbox that cannot be reached.
        """
        rows = await asyncio.to_thread(journal.rows, provider_id)
        rows = [row for row in rows if lane_id is None or row["lane_id"] == lane_id]
        self._dismissed.update((provider_id, row["lane_id"]) for row in rows)
        if lane_id is not None:
            self._dismissed.add((provider_id, lane_id))
        await self._resolve_notifications(rows)
        await asyncio.to_thread(journal.forget, provider_id, lane_id)
        self._release(provider_id, lane_id)

    def reserved_gpus(self) -> dict[int, set[int]]:
        """GPUs of locked lanes still to come back; the planner skips them."""
        union = {pid: set().union(*lanes.values()) for pid, lanes in self._reserved.items() if lanes}
        return {pid: gpus for pid, gpus in union.items() if gpus}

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
        """An operator does not want the lane back; returns the entries gone.

        A lane the worker lacks also leaves its locks' restore records.
        """
        # Before any await: every command dispatched from now on is stopped.
        self._dismissed.add((provider_id, lane_id))
        try:
            row = await asyncio.to_thread(journal.get, provider_id, lane_id)
            if row is None:
                self._dismissed.discard((provider_id, lane_id))
                return 0
            if lane_id not in self._present(provider_id):
                # The journal entry goes below, once, after this write.
                await self.planner.forget_restored_lane(provider_id, lane_id, drop_journal=False)
            if not await self._resolve_notifications([row]):
                raise RuntimeError("The failure notification could not be resolved; try again")
            removed = await asyncio.to_thread(journal.forget, provider_id, lane_id)
        except BaseException:
            self._dismissed.discard((provider_id, lane_id))
            raise
        self._release(provider_id, lane_id)
        return removed

    async def _complete(self, provider_id: int, lane_id: str) -> None:
        """The lane is back as recorded: its alert is resolved, then the journal entry goes.

        When the alert cannot be resolved the entry stays, and the next pass completes it again.
        """
        row = await asyncio.to_thread(journal.get, provider_id, lane_id)
        if row is not None:
            if not await self._resolve_notifications([row]):
                return
            await asyncio.to_thread(journal.forget, provider_id, lane_id)
        self._release(provider_id, lane_id)

    async def _resolve_notifications(self, rows: list[dict]) -> bool:
        """Mark the failure alerts of these entries read for every admin; False if one could not be."""
        done = True
        for row in rows:
            if row["attempts"] < 1:
                continue  # never reported
            if not await self.resolve(self._event_key(row)):
                done = False
        return done

    @staticmethod
    def _event_key(row: dict) -> str:
        return f"lane-restore-failed:{row['provider_id']}:{row['lane_id']}:{row['displaced_at'].isoformat()}"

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
            # Sleepers first, each asleep before an awake lane takes its GPUs.
            # Locked lanes go first within each: they hold the GPUs of others.
            for row in sorted(rows, key=lambda item: (not item["sleeping"], not self._locked(item))):
                # Fresh: an operator may have dismissed or retried it meanwhile.
                current = await asyncio.to_thread(journal.get, provider_id, row["lane_id"])
                if current is None:
                    continue
                if not self._locked(current):
                    # The lock was released meanwhile: nobody wants it back automatically.
                    await self._complete(provider_id, current["lane_id"])
                    continue
                await self._notify_if_due(current)
                await self._restore_lane(provider_id, current, self._present(provider_id).get(current["lane_id"]))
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
        if (provider_id, lane_id) in self._dismissed:
            return
        if lane is not None:
            if lane.get("transition") is not None or lane.get("runtime_state") in _WAITING:
                return
            if lane.get("runtime_state") in _SERVING:
                await self._settle_present(provider_id, row, lane)
                return
        if not self._due(row) or benchmark_reservations.is_nightly_reserved(provider_id, str(config["model"])):
            return
        restorer = self._restorer(provider_id, lane_id)
        try:
            if row["sleeping"]:
                # Before the load: its sleep is owed, whatever the load reports.
                await asyncio.to_thread(journal.mark_restored, provider_id, lane_id)
            if lane is not None:
                # It exists but does not serve; add_lane would refuse it.
                await restorer.remove_lane(provider_id, lane_id)
            await restorer.add_lane(provider_id, config)
            if row["sleeping"]:
                await restorer.sleep_lane(provider_id, config)
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001 - every failure is journaled and retried or reported
            if (provider_id, lane_id) not in self._dismissed:
                await self._record_failure(provider_id, row, exc)
            return
        await self._complete(provider_id, lane_id)
        logger.info("Restored lane %s on provider=%s after %s", lane_id, provider_id, row["reason"])

    async def _settle_present(self, provider_id: int, row: dict, lane: dict) -> None:
        """A lane the worker serves: done, unless its sleep is still owed."""
        asleep = lane.get("sleep_state") == "sleeping" or lane.get("runtime_state") == "sleeping"
        if not (row["restored"] and row["sleeping"]) or asleep:
            await self._complete(provider_id, row["lane_id"])  # never stopped, or back as recorded
            return
        if not self._due(row):
            return
        try:
            await self._restorer(provider_id, row["lane_id"]).sleep_lane(provider_id, row["lane_config"])
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001 - journaled and retried or reported
            if (provider_id, row["lane_id"]) not in self._dismissed:
                await self._record_failure(provider_id, row, exc)
            return
        await self._complete(provider_id, row["lane_id"])

    def _restorer(self, provider_id: int, lane_id: str) -> LaneRestorer:
        """A restorer whose commands stop once the lane is dismissed."""

        def guard() -> None:
            if (provider_id, lane_id) in self._dismissed:
                raise _Dismissed(f"lane {lane_id} was dismissed")

        return LaneRestorer(self.registry, before_dispatch=guard)

    def _due(self, row: dict) -> bool:
        """Whether the next attempt may go: it is time."""
        return bool(row["due"])

    async def _record_failure(self, provider_id: int, row: dict, exc: Exception) -> None:
        attempts = row["attempts"] + 1
        exponent = min(attempts - 1, _MAX_BACKOFF_EXPONENT)
        delay = min(RETRY_DELAY_S * 2**exponent, MAX_LOCKED_DELAY_S)
        error = str(exc) or type(exc).__name__
        logger.warning(
            "Restoring lane %s on provider=%s failed (attempt %d): %s", row["lane_id"], provider_id, attempts, error
        )
        await asyncio.to_thread(journal.mark_failed, provider_id, row["lane_id"], error, delay, gave_up=False)
        row.update(attempts=attempts, last_error=error, status="pending")
        await self._notify_if_due(row)

    # ------------------------------------------------------------------
    # Notification
    # ------------------------------------------------------------------

    async def _notify_if_due(self, row: dict) -> None:
        """Tell the admins once; tried again until the inbox takes it."""
        if row.get("notified_at") is not None or row["attempts"] < 1:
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
        key = self._event_key(row)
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
        return self._locked_lane(int(row["provider_id"]), row["lane_id"])

    def _locked_lane(self, provider_id: int, lane_id: str) -> bool:
        return self.planner.is_lane_locked(provider_id, lane_id) or self.planner.is_worker_locked(provider_id)

    def _present(self, provider_id: int) -> dict[str, dict]:
        """The lanes the worker reports, by id."""
        runtime = (self.registry.peek_runtime_snapshot(provider_id) or {}).get("runtime") or {}
        return {str(lane.get("lane_id")): lane for lane in runtime.get("lanes") or [] if isinstance(lane, dict)}

    def _reserve(self, provider_id: int, entries: dict[str, dict]) -> None:
        for lane_id, entry in entries.items():
            if not self._locked_lane(provider_id, lane_id):
                continue
            self._reserved.setdefault(provider_id, {})[lane_id] = self._gpus(provider_id, entry["lane_config"])

    def _release(self, provider_id: int, lane_id: str | None) -> None:
        """Drop one lane's claim, or all of the worker's; others keep theirs."""
        if lane_id is None:
            self._reserved.pop(provider_id, None)
        else:
            self._reserved.get(provider_id, {}).pop(lane_id, None)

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
