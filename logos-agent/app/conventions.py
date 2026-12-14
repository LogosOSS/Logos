"""What this repository expects, told to the agent before it starts.

Every line here was learned the expensive way — a review round spent on
something a sentence could have prevented. An unattended agent cannot ask,
so the things a new colleague would be told in their first week are told to
it in its task instead.

Kept in one place because it is one contract, and appended to every task so
none of them can quietly drift from it.
"""

from __future__ import annotations

import json
import logging
import time
from dataclasses import dataclass
from pathlib import Path
from typing import Any

from . import db, repository_context
from .config import REPLY_FILE, REVIEW_COMMENTS_FILE, REVIEW_FINDING_CHARS

logger = logging.getLogger(__name__)

REVIEW_OUTPUT = (
    f"After completing the review, write exactly one word to `$LOGOS_ARTIFACT_DIR/{REPLY_FILE}`. "
    "Use `Accepted` to approve if there are no blocking issues. Skip nits and optional suggestions. "
    "Use `Rejected` to request changes if the diff introduces a concrete problem that must be fixed "
    "before merging. If you cannot review the diff, leave the verdict file absent. "
    "Keep summaries and checks in your private final message.\n\n"
    f"Only for `Rejected`, write the blocking findings to `$LOGOS_ARTIFACT_DIR/{REVIEW_COMMENTS_FILE}` "
    'as a nonempty JSON list of `{"path": ..., "line": ..., "body": ...}` objects. '
    "Use a repository-relative path and a changed line number on the new side of the diff. "
    "Explain the impact and required fix in one or two short sentences per finding "
    f"({REVIEW_FINDING_CHARS} characters maximum)."
)

# Conventions every session is held to, whatever kind of work it is.
HOUSE_RULES = (Path(__file__).with_name("prompts") / "house_rules.txt").read_text(encoding="utf-8").strip()


# What the sandbox is, told to the agent inside it. Here rather than only in
# the session script so that it can be shown on the page and adjusted from
# it: this is the half of the prompt that describes the room the agent works
# in, and it is the half most worth tuning after watching a few sessions.
ENVIRONMENT_NOTES = (Path(__file__).with_name("prompts") / "environment_notes.txt").read_text(encoding="utf-8").strip()


@dataclass(frozen=True)
class Instructions:
    """The standing text every session is given, as it stands right now."""

    house_rules: str = HOUSE_RULES
    environment_notes: str = ENVIRONMENT_NOTES
    # Whether each half is the default the code ships with, or an operator's
    # own. Shown on the page, because "this is the default" and "somebody
    # decided this" are different things to read.
    house_rules_default: bool = True
    environment_notes_default: bool = True
    updated_by: str = ""


DEFAULTS = Instructions()

_cached: Instructions = DEFAULTS
_read_at: float = 0.0
# Bumped whenever the stored text changes. A read that was already in
# flight when somebody saved has read the old row, and must not put it back
# in the cache: without this the page shows the new text, the next five
# seconds of sessions are built from the old one, and nothing looks wrong.
_generation: int = 0
# Long enough that building a task costs no query, short enough that an
# edit reaches the next session rather than the next restart.
_CACHE_S = 5.0


async def current() -> Instructions:
    """The instructions in force, from a short-lived cache."""
    global _cached, _read_at
    now = time.monotonic()
    if now - _read_at < _CACHE_S:
        return _cached
    started_at = _generation
    try:
        row = await db.get_instructions()
    except Exception as exc:
        logger.warning("could not read the agent instructions; using the last known text: %s", exc)
        return _cached
    fresh = _from_row(row)
    if started_at != _generation:
        # Overtaken while we were reading. What we have is the text as it
        # was before the save, so it is returned to this caller and thrown
        # away rather than cached.
        return fresh
    _read_at = now
    _cached = fresh
    return _cached


def _from_row(row: dict[str, Any] | None) -> Instructions:
    """A stored row as instructions, with null meaning "what the code ships".

    Null and empty are deliberately different: an empty override is an
    operator saying "say nothing here", which is a decision, and a null is
    the absence of one.
    """
    if not row:
        return DEFAULTS
    house = row.get("house_rules")
    notes = row.get("environment_notes")
    return Instructions(
        house_rules=HOUSE_RULES if house is None else str(house),
        environment_notes=ENVIRONMENT_NOTES if notes is None else str(notes),
        house_rules_default=house is None,
        environment_notes_default=notes is None,
        updated_by=str(row.get("updated_by") or ""),
    )


async def set_instructions(
    *,
    house_rules: str | None | db.Unchanged = db.UNCHANGED,
    environment_notes: str | None | db.Unchanged = db.UNCHANGED,
    by: str,
) -> Instructions:
    """Store an override, clear one by passing None, keep one by leaving it out."""
    global _generation, _read_at
    await db.set_instructions(house_rules=house_rules, environment_notes=environment_notes, updated_by=by)
    _generation += 1
    _read_at = 0.0
    return await current()


def forget() -> None:
    """Drop the cache — for tests, and after a write."""
    global _cached, _read_at
    _cached, _read_at = DEFAULTS, 0.0


GENERIC_ENVIRONMENT_NOTES = (
    (Path(__file__).with_name("prompts") / "repository_environment.txt").read_text(encoding="utf-8").strip()
)


_REPOSITORY_NOTES = json.loads(
    (Path(__file__).with_name("prompts") / "repository_notes.json").read_text(encoding="utf-8")
)


def repository_environment_notes(
    *, egress_hosts: list[str], may_comment: bool, sandboxed: bool, egress_unrestricted: bool = False
) -> str:
    """The environment notes of a linked repository's session, from what it may do."""
    if egress_unrestricted:
        network = _REPOSITORY_NOTES["unrestricted"]
    elif egress_hosts:
        network = _REPOSITORY_NOTES["hosts"].replace("{hosts}", ", ".join(egress_hosts))
    else:
        network = _REPOSITORY_NOTES["offline"]
    lines = [GENERIC_ENVIRONMENT_NOTES, network]
    if sandboxed:
        lines.extend(
            (
                _REPOSITORY_NOTES["cache"],
                _REPOSITORY_NOTES["comment" if may_comment else "read"],
                _REPOSITORY_NOTES["close"],
            )
        )
    return "\n".join(lines)


async def for_task(task: str) -> str:
    """One task, followed by the conventions it has to hold to."""
    target = repository_context.current()
    if target:
        return (
            f"{task.strip()}\n\n{GENERIC_ENVIRONMENT_NOTES}\n\n"
            f"Repository: {target['repo_slug']}\nBase branch: {target.get('branch') or 'main'}\n"
            f"Build and test command: {target.get('verification_command') or '(not configured)'}\n\n"
            f"Repository instructions:\n{target.get('agent_instructions') or '(follow the repository documentation)'}"
        )
    rules = (await current()).house_rules.strip()
    return f"{task.strip()}\n\n{rules}" if rules else task.strip()
