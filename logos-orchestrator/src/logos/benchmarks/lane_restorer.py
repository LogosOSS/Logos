"""Puts a lane back on a worker and confirms that it serves again.

Nightly and calibration share these steps; only their lease differs.
"""

import asyncio
from typing import Any, Callable

from logos.benchmarks.guidellm_runner import lane_is_serving
from logos.benchmarks.nightly import configured_lane_id
from logos.logosnode_registry import LogosNodeCommandError

READY_TIMEOUT_SECONDS = 15 * 60


def lane_not_found(error: Exception, lane_id: str) -> bool:
    return str(error) == str(KeyError(f"Lane '{lane_id}' not found"))


def lane_is_ready(lane: dict | None, recovery: dict) -> bool:
    """Whether the lane serves with the expected settings, idle and awake."""
    return (
        lane is not None
        and lane.get("model") == recovery["model"]
        and (
            lane.get("lane_config") == recovery["lane_config"]
            if recovery.get("exact")
            else (lane.get("lane_config") or {}).get("vllm_config") == recovery["vllm_config"]
        )
        and lane_is_serving(lane)
        and lane.get("sleep_state") in {"awake", "unsupported"}
        and lane.get("transition") is None
        and lane.get("active_requests") == 0
        and not any((lane.get("backend_metrics") or {}).get(key) for key in ("requests_running", "queue_waiting"))
    )


class LaneRestorer:
    """Worker commands that restore a lane. ``require_lease`` may raise."""

    def __init__(
        self,
        registry,
        *,
        require_lease: Callable[[], None] = lambda: None,
        lease_alive: Callable[[], bool] = lambda: True,
        timeout_seconds: Callable[[], float] = lambda: READY_TIMEOUT_SECONDS,
        before_dispatch: Callable[[], None] = lambda: None,
    ):
        self.registry = registry
        self.require_lease = require_lease
        # Runs right before a command is written; raising stops that command.
        self.before_dispatch = before_dispatch
        self.lease_alive = lease_alive
        self.timeout_seconds = timeout_seconds

    def _dispatched(self, replies: list) -> Callable[[Any], None]:
        def hook(future: Any) -> None:
            self.before_dispatch()
            replies.append(future)

        return hook

    async def add_lane(self, provider_id: int, config: dict[str, Any]) -> None:
        """Add the lane with its recorded config and wait until it serves."""
        self.require_lease()
        lane_id = configured_lane_id(config)
        expectation = {"model": config["model"], "lane_config": config, "exact": True}
        replies: list = []
        try:
            # Dispatch even when the lane appears present. The worker serializes
            # mutations of this ID, including a deletion whose reply was lost.
            lane = await self.registry.send_command(
                provider_id, "add_lane", config, timeout_seconds=900, on_dispatched=self._dispatched(replies)
            )
        except LogosNodeCommandError:
            if not replies:
                raise
            runtime = await self.registry.send_command(provider_id, "get_lanes", {}, timeout_seconds=30)
            lane = next((item for item in runtime.get("lanes", []) if item.get("lane_id") == lane_id), None)
            if lane is None:
                raise
        if lane.get("model") != config["model"] or lane.get("lane_id") != lane_id:
            raise RuntimeError(f"Worker returned a different lane while restoring {lane_id}")
        actual = lane.get("lane_config")
        if actual is None:
            raise RuntimeError(f"Worker did not report the configuration for lane {lane_id}")
        if actual != config:
            self.require_lease()
            # A normal add applies node defaults. Restore any explicit live
            # overrides a previous operation had set on the original lane.
            await self.registry.send_command(
                provider_id,
                "reconfigure_lane",
                {"lane_id": lane_id, "updates": config, "require_idle": True, "force_restart": True},
                timeout_seconds=900,
                on_dispatched=self._dispatched(replies),
            )
        await self.wait_for_lane_status(provider_id, lane_id, replies[-1].result(), expectation)
        self.registry.update_desired_lane_add(provider_id, config, lane_id=lane_id)

    async def remove_lane(self, provider_id: int, lane_id: str) -> None:
        """Remove a lane that does not serve and wait until it is gone."""
        self.require_lease()
        replies: list = []
        try:
            await self.registry.send_command(
                provider_id,
                "delete_lane",
                {"lane_id": lane_id},
                timeout_seconds=900,
                on_dispatched=self._dispatched(replies),
            )
        except LogosNodeCommandError as exc:
            if not lane_not_found(exc, lane_id):
                raise
        if replies:
            await self.wait_for_lane_status(provider_id, lane_id, replies[0].result(), None)

    async def sleep_lane(self, provider_id: int, config: dict[str, Any]) -> None:
        """Put a restored lane to sleep and wait until it is reported asleep."""
        self.require_lease()
        lane_id = configured_lane_id(config)
        replies: list = []
        await self.registry.send_command(
            provider_id,
            "sleep_lane",
            {"lane_id": lane_id, "level": 1},
            timeout_seconds=900,
            on_dispatched=self._dispatched(replies),
        )
        await self.wait_for_lane_status(
            provider_id, lane_id, replies[-1].result(), {"model": config["model"], "sleeping": True}
        )

    async def wait_for_lane_status(self, provider_id: int, lane_id: str, answer, recovery: dict | None) -> None:
        """Wait for a fresh status that shows the expected lane state.

        ``recovery`` None expects the lane gone, ``sleeping`` asleep.
        """
        state = "awaiting a fresh status"
        timeout = self.timeout_seconds()
        try:
            async with asyncio.timeout(timeout):
                while True:
                    if not self.lease_alive() or not self.registry.is_provider_online(provider_id):
                        raise RuntimeError(f"Lost the worker or maintenance lock while restoring lane {lane_id}")
                    if self.registry.reflects_command(provider_id, answer):
                        snapshot = self.registry.peek_runtime_snapshot(provider_id) or {}
                        lanes = (snapshot.get("runtime") or {}).get("lanes") or []
                        lane = next((item for item in lanes if item.get("lane_id") == lane_id), None)
                        if recovery is None:
                            confirmed = lane is None
                        elif recovery.get("sleeping"):
                            confirmed = (
                                lane is not None
                                and lane.get("sleep_state") == "sleeping"
                                and lane.get("transition") is None
                            )
                        else:
                            confirmed = lane_is_ready(lane, recovery)
                        if confirmed:
                            return
                        state = (
                            "lane missing"
                            if lane is None
                            else (
                                f"runtime={lane.get('runtime_state')}, sleep={lane.get('sleep_state')}, "
                                f"transition={lane.get('transition')}, active_requests={lane.get('active_requests')}"
                            )
                        )
                    await asyncio.sleep(1)
        except TimeoutError as exc:
            expected = (
                "absent"
                if recovery is None
                else "sleeping" if recovery.get("sleeping") else "ready with those settings"
            )
            raise RuntimeError(
                f"Worker {provider_id} did not report that lane {lane_id} {expected} " f"within {timeout:g}s ({state})."
            ) from exc
