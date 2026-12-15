"""What an operator can change about the runner while it is running.

The environment configures a deployment. This configures a moment: stopping
the automation and lowering the parallel ceiling are things somebody needs
*during* something, from the page they are already looking at — not by
editing an `.env` on a host and restarting a service that is in the middle of
ten sessions.

The kill switch has two halves, because "stop" means two different things
depending on what is wrong:

* **draining** — start nothing new. What is already running runs to the end,
  and a paused session may still resume. This is what you want when the
  agent's *work* is fine but you need the fleet to go quiet, or before a
  deploy.
* **paused** — hand everything back now. Running sessions are paused on the
  next pass and nothing resumes until the switch is released. Paused, not
  cancelled: the work survives and picks up mid-task.

Alongside it, a ceiling for now, overriding the configured one.

All of it is persisted, because a runner that forgets it was stopped is not
stopped, and read through a short-lived cache so the scheduler can consult it
on every decision without a query each time.
"""

from __future__ import annotations

import logging
import time
from dataclasses import dataclass, replace

from . import db, memory_budget
from .config import settings

logger = logging.getLogger(__name__)

# How long a reading is reused. Short enough that pressing the switch takes
# effect on the next pass, long enough that the scheduler does not query per
# decision.
_CACHE_S = 2.0

RUNNING = "running"
DRAINING = "draining"
PAUSED = "paused"
MODES = (RUNNING, DRAINING, PAUSED)


@dataclass(frozen=True)
class Controls:
    """The runtime state of the operator controls."""

    mode: str = RUNNING
    mode_reason: str = ""
    # None means "whatever the environment configured".
    max_parallel_override: int | None = None
    # The memory of one session; None means LOGOS_AGENT_SESSION_MEMORY_MB.
    session_memory_override: int | None = None
    updated_by: str = ""

    # The operator API uses the last limits reported by the dedicated worker.
    # `remote` without a reported budget means that no worker has reported.
    remote: bool = False
    configured_memory_mb: int | None = None
    reported_budget: memory_budget.Budget | None = None

    @property
    def budget(self) -> memory_budget.Budget | None:
        return self.reported_budget if self.remote else memory_budget.current()

    def _budget_holds(self, session_mb: int) -> int:
        """How many sessions of ``session_mb`` may run at once before an operator lowers it."""
        budget = self.budget
        if budget is not None:
            return budget.ceiling(session_mb)
        return 0 if self.remote else memory_budget.UNBUDGETED_PARALLEL

    @property
    def paused(self) -> bool:
        """Whether running sessions must be handed back to the platform."""
        return self.mode == PAUSED

    @property
    def session_memory_mb(self) -> int:
        """The memory limit a session started now gets."""
        default = self.configured_memory_mb or settings.session_memory_mb
        return default if self.session_memory_override is None else self.session_memory_override

    @property
    def max_parallel_available(self) -> int:
        """The most sessions that may run at once: what the memory budget holds."""
        return self._budget_holds(self.session_memory_mb)

    @property
    def max_parallel(self) -> int:
        """The ceiling in force. An operator can lower it, never raise it above what is available."""
        available = self.max_parallel_available
        return available if self.max_parallel_override is None else min(self.max_parallel_override, available)

    def parallel_for(self, memory_override_mb: int | None) -> int:
        """The ceiling for a session; one with its own memory is admitted by the memory actually reserved.

        Sessions of different sizes share the budget, so the count of such a session is bounded only by
        the most sessions the budget could hold at all.
        """
        if memory_override_mb is None:
            return self.max_parallel
        most = self._budget_holds(memory_budget.MIN_SESSION_MB)
        return most if self.max_parallel_override is None else min(most, self.max_parallel_override)

    @property
    def _reason_suffix(self) -> str:
        return f" ({self.mode_reason})" if self.mode_reason else ""

    def admission_block(self, memory_override_mb: int | None = None) -> str:
        """Why nothing new may start right now, or an empty string."""
        if self.mode == PAUSED:
            return f"the runner is paused{self._reason_suffix}"
        if self.mode == DRAINING:
            return f"the runner is draining: no new sessions{self._reason_suffix}"
        if self.parallel_for(memory_override_mb) <= 0:
            budget = self.budget
            if (
                memory_override_mb is None
                and self.max_parallel_override != 0
                and budget is not None
                and budget.ceiling(self.session_memory_mb) <= 0
            ):
                return f"the memory budget holds no session: {budget.describe(self.session_memory_mb)}"
            return "the parallel ceiling is set to zero"
        return ""

    def may_resume(self) -> bool:
        """Whether a paused session may be resumed at all.

        Draining does not hold work back that is already under way — that is
        the difference between it and a pause.
        """
        return self.mode != PAUSED


DEFAULT = Controls()

# What the runner assumes before it has ever managed to read its controls:
# nothing may start, and nothing resumes. A process restarted during a
# database outage must not decide that the persisted `paused` it cannot see
# means `running` — the whole point of persisting the switch is that a
# restart does not release it.
UNREAD = Controls(mode=PAUSED, mode_reason="the runner has not read its controls yet")

_cached: Controls = UNREAD
_read_at: float = 0.0
_ever_read: bool = False


def cached() -> Controls:
    """The last reading, without touching the database."""
    return _cached


async def current() -> Controls:
    """The controls as they are now, from a cache of a couple of seconds.

    A database that cannot be read leaves the previous reading in place: the
    controls are an operator's intent, and forgetting a pause because of a
    transient error would be the wrong way to fail.
    """
    global _cached, _read_at, _ever_read
    now = time.monotonic()
    if _ever_read and now - _read_at < _CACHE_S:
        return _cached
    try:
        row = await db.get_controls()
    except Exception as exc:
        # Keep whatever was last known — which, before the first successful
        # read, is the state that blocks everything.
        logger.warning("could not read the runner controls; keeping the previous reading: %s", exc)
        return _cached
    _read_at = now
    _ever_read = True
    if row is None:
        _cached = DEFAULT
        return _cached
    override = row.get("max_parallel")
    memory = row.get("session_memory_mb")
    mode = str(row.get("mode") or RUNNING)
    fresh = Controls(
        mode=mode if mode in MODES else RUNNING,
        mode_reason=str(row.get("mode_reason") or ""),
        max_parallel_override=int(override) if override is not None else None,
        session_memory_override=int(memory) if memory is not None else None,
        updated_by=str(row.get("updated_by") or ""),
    )
    if fresh != _cached:
        logger.info(
            "runner controls: %s, max parallel=%s, %s MiB per session%s",
            fresh.mode,
            fresh.max_parallel,
            fresh.session_memory_mb,
            f" (set by {fresh.updated_by})" if fresh.updated_by else "",
        )
    _cached = fresh
    return _cached


async def set_mode(*, mode: str, reason: str, by: str) -> Controls:
    """Run, drain, or pause."""
    if mode not in MODES:
        raise ValueError(f"unknown mode '{mode}' (expected one of {', '.join(MODES)})")
    await db.set_controls(mode=mode, mode_reason=reason if mode != RUNNING else "", updated_by=by)
    return await _refresh()


async def set_max_parallel(*, limit: int | None, by: str) -> Controls:
    """Set or clear the runtime ceiling on concurrent sessions."""
    await db.set_controls(max_parallel=limit, clear_max_parallel=limit is None, updated_by=by)
    return await _refresh()


async def set_session_memory(*, memory_mb: int | None, by: str) -> Controls:
    """Set or clear the memory of one session. Sessions already started keep theirs."""
    await db.set_controls(session_memory_mb=memory_mb, clear_session_memory_mb=memory_mb is None, updated_by=by)
    return await _refresh()


async def _refresh() -> Controls:
    global _read_at
    _read_at = 0.0
    return await current()


def forget() -> None:
    """Drop the cache, back to the state that has read nothing."""
    global _cached, _read_at, _ever_read
    _cached, _read_at, _ever_read = UNREAD, 0.0, False


__all__ = [
    "DRAINING",
    "UNREAD",
    "MODES",
    "PAUSED",
    "RUNNING",
    "Controls",
    "DEFAULT",
    "cached",
    "current",
    "forget",
    "replace",
    "set_max_parallel",
    "set_mode",
    "set_session_memory",
]
