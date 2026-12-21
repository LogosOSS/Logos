"""Puts locked lanes back that a calibration stopped, beside normal operation.

Only a lane an operator locked, or a lane of a locked worker, is journaled and
loaded again once the worker is free; every other lane stays off. A lane that
does not come back is retried without limit, until an operator unloads it.
"""

import asyncio
import logging
from typing import Any

from logos.benchmarks import lane_displacements as journal
from logos.benchmarks import nightly_store
from logos.benchmarks.lane_restorer import LaneRestorer
from logos.benchmarks.reservations import benchmark_reservations
from logos.capacity.lane_restore import observed_lanes

logger = logging.getLogger(__name__)

RETRY_DELAY_S = 120.0
MAX_LOCKED_DELAY_S = 900.0
# Doubling past this changes nothing: the delay is capped long before.
_MAX_BACKOFF_EXPONENT = 16
_SERVING = {"loaded", "running", "sleeping"}
# A lane in these states is on its way or waiting for the planner.
_WAITING = {"starting", "cold"}


# Lanes the worker is waking or putting to sleep are journaled with the state
# the transition ends in: calibration waits for it and then removes the lane.
_SETTLING_SLEEP = {"waking": False, "draining": True, "falling_asleep": True}


class _Unloaded(Exception):
    """An operator unloaded the lane: no later command may go out for it."""


class LaneRestoreService:
    def __init__(self, registry, planner):
        self.registry = registry
        self.planner = planner
        self._tasks: dict[int, asyncio.Task] = {}
        # GPUs of the locked lanes still to come back, by worker and lane.
        self._reserved: dict[int, dict[str, set[int]]] = {}
        # Lanes an operator unloaded. A restore step that already holds the
        # lane's row stops at its next dispatch; a new journal entry clears it.
        self._unloaded: set[tuple[int, str]] = set()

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
        self._unloaded.difference_update((provider_id, lane_id) for lane_id in entries)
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

    def forget(self, provider_id: int, lane_id: str | None = None) -> None:
        """An operator unloads the lane on purpose: it is not put back.

        A restore step that already holds the lane's row stops at its next dispatch.
        """
        if lane_id is None:
            fenced = [row["lane_id"] for row in journal.rows() if row["provider_id"] == provider_id]
        else:
            fenced = [lane_id]
        self._unloaded.update((provider_id, lane) for lane in fenced)
        journal.forget(provider_id, lane_id)
        self._release(provider_id, lane_id)

    def forget_model(self, model_name: str) -> int:
        """A model left the catalog: its journaled lanes are not put back, on any worker.

        Every lane of the model is fenced first, so a restore step that already holds its row stops at its next
        dispatch, and then the entries go; this does not depend on a live lane being there.
        """
        fenced = [
            (row["provider_id"], row["lane_id"])
            for row in journal.rows()
            if model_name in (row.get("model_name"), (row.get("lane_config") or {}).get("model"))
        ]
        self._unloaded.update(fenced)
        gone = journal.forget_model(model_name)
        self._unloaded.update(gone)
        for provider_id, lane_id in {*fenced, *gone}:
            self._release(provider_id, lane_id)
        return len(gone)

    def owns(self, provider_id: int, lane_id: str) -> bool:
        """Whether the journal brings this lane back; the planner leaves it alone."""
        return lane_id in self._reserved.get(provider_id, {})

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
            self._reserve(row["provider_id"], {row["lane_id"]: {"lane_config": row["lane_config"]}})
        for provider_id in sorted({row["provider_id"] for row in rows}):
            task = self._tasks.get(provider_id)
            if task is not None and not task.done():
                continue
            self._tasks[provider_id] = asyncio.create_task(
                self._restore_worker(provider_id), name=f"lane-restore-{provider_id}"
            )

    async def _complete(self, provider_id: int, lane_id: str) -> None:
        """The lane is back as recorded: only the journal entry goes."""
        await asyncio.to_thread(journal.forget, provider_id, lane_id)
        self._release(provider_id, lane_id)

    async def _restore_worker(self, provider_id: int) -> None:
        try:
            rows = await asyncio.to_thread(journal.rows, provider_id)
            if not self._worker_ready(provider_id):
                return
            # Sleepers first, each asleep before an awake lane takes its GPUs.
            # An awake lane waits while a sleeper on its GPUs is still to come back.
            blocked: set[int] = set()
            for row in sorted(rows, key=lambda item: not item["sleeping"]):
                # Fresh: an operator may have unloaded it meanwhile.
                current = await asyncio.to_thread(journal.get, provider_id, row["lane_id"])
                if current is None:
                    continue
                if not self._locked(current):
                    # The lock was released meanwhile: nobody wants it back automatically.
                    await self._complete(provider_id, current["lane_id"])
                    continue
                gpus = self._gpus(provider_id, current["lane_config"])
                if not current["sleeping"] and blocked & gpus:
                    continue
                await self._restore_lane(provider_id, current, self._present(provider_id).get(current["lane_id"]))
                if current["sleeping"] and await asyncio.to_thread(journal.get, provider_id, current["lane_id"]):
                    blocked |= gpus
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
        if (provider_id, lane_id) in self._unloaded:
            return
        if lane is not None:
            if lane.get("transition") is not None or lane.get("runtime_state") in _WAITING:
                return
            if lane.get("runtime_state") in _SERVING:
                await self._settle_present(provider_id, row, lane)
                return
        if not row["due"] or benchmark_reservations.is_nightly_reserved(provider_id, str(config["model"])):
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
            if (provider_id, lane_id) not in self._unloaded:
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
        if not row["due"]:
            return
        try:
            await self._restorer(provider_id, row["lane_id"]).sleep_lane(provider_id, row["lane_config"])
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001 - journaled and retried or reported
            if (provider_id, row["lane_id"]) not in self._unloaded:
                await self._record_failure(provider_id, row, exc)
            return
        await self._complete(provider_id, row["lane_id"])

    def _restorer(self, provider_id: int, lane_id: str) -> LaneRestorer:
        """A restorer whose commands stop once the lane is unloaded."""

        def guard() -> None:
            if (provider_id, lane_id) in self._unloaded:
                raise _Unloaded(f"lane {lane_id} was unloaded")

        return LaneRestorer(self.registry, before_dispatch=guard)

    async def _record_failure(self, provider_id: int, row: dict, exc: Exception) -> None:
        attempts = row["attempts"] + 1
        exponent = min(attempts - 1, _MAX_BACKOFF_EXPONENT)
        delay = min(RETRY_DELAY_S * 2**exponent, MAX_LOCKED_DELAY_S)
        error = str(exc) or type(exc).__name__
        logger.warning(
            "Restoring lane %s on provider=%s failed (attempt %d): %s", row["lane_id"], provider_id, attempts, error
        )
        await asyncio.to_thread(journal.mark_failed, provider_id, row["lane_id"], delay)
        row.update(attempts=attempts)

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
        # An override of the CUDA visibility or numbering decides which GPUs the
        # engine opens, so gpu_devices says nothing: the lane may use any of them.
        overrides = (lane_config.get("vllm_config") or {}).get("env_overrides") or {}
        remapped = (
            "CUDA_VISIBLE_DEVICES" in overrides or overrides.get("CUDA_DEVICE_ORDER", "PCI_BUS_ID") != "PCI_BUS_ID"
        )
        if raw and raw.lower() not in {"all", "none"} and not remapped:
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
