"""Validate and propagate the commit an administrator approved for a model.

The approval is the flag together with the full commit hash the admin reviewed, pinned as ``--revision`` and
``--code-revision``: a repository that moves on cannot run changed code under the old approval. It belongs to the
model, not to a worker: saving it on one worker puts it into the configuration of every worker that lists the model
and has no other commit pinned, and removing it takes it from the workers that carry the same commit.
"""

from __future__ import annotations

import re
from typing import Any

REASON = "requires-trust-remote-code"
FLAG = "--trust-remote-code"
REVISION_FLAG = "--revision"
CODE_REVISION_FLAG = "--code-revision"
_COMMIT = re.compile(r"[0-9a-f]{40}")


def entry_allows_remote_code(entry: dict[str, Any]) -> bool:
    """Whether the model's own configuration carries the flag; the worker-wide arguments do not count."""
    for source in ("capability", "overrides"):
        args = (entry.get(source) or {}).get("extra_args") or []
        if FLAG in args:
            return True
    return False


def _args(entry: dict[str, Any]) -> list[str]:
    """The extra arguments of the entry; the overrides come after the capability and win."""
    return [str(a) for source in ("capability", "overrides") for a in (entry.get(source) or {}).get("extra_args") or []]


def _value_of(args: list[str], flag: str) -> str | None:
    """The value of a flag spelled ``flag value`` or ``flag=value``; the last occurrence wins."""
    value: str | None = None
    for index, arg in enumerate(args):
        if arg == flag and index + 1 < len(args):
            value = args[index + 1]
        elif arg.startswith(flag + "="):
            value = arg.split("=", 1)[1]
    return value


def _without(args: list[str], flags: tuple[str, ...]) -> list[str]:
    """The arguments without the given flags and their values."""
    kept: list[str] = []
    skip = False
    for arg in args:
        if skip:
            skip = False
        elif arg in flags:
            skip = True
        elif not any(arg.startswith(flag + "=") for flag in flags):
            kept.append(arg)
    return kept


def pinned_commit(entry: dict[str, Any]) -> str | None:
    """The full commit hash the entry pins as ``--revision``; None for no pin or a branch, tag or short hash."""
    value = _value_of(_args(entry), REVISION_FLAG)
    return value if value is not None and _COMMIT.fullmatch(value) else None


def pin_errors(entry: dict[str, Any]) -> list[str]:
    """Why the flag of the entry is not an approval of one commit; empty when it is or the flag is absent."""
    if not entry_allows_remote_code(entry):
        return []
    args = _args(entry)
    revision = _value_of(args, REVISION_FLAG)
    code_revision = _value_of(args, CODE_REVISION_FLAG)
    if revision is None or not _COMMIT.fullmatch(revision):
        return [f"{FLAG} needs {REVISION_FLAG} with the full 40-character commit hash that was reviewed"]
    if code_revision is not None and code_revision != revision:
        return [f"{CODE_REVISION_FLAG} must be the commit hash of {REVISION_FLAG}"]
    return []


def with_remote_code(
    entry: dict[str, Any], allowed: bool, commit: str | None = None, replacing: str | None = None
) -> dict[str, Any] | None:
    """The entry with the approval of ``commit`` set or withdrawn, or None when nothing changes for it.

    Allowing pins the commit and sets the flag; an entry that pins another commit is left alone, its worker needs
    its own approval, unless that commit is the one ``replacing`` names: the approval moves to the new commit.
    Withdrawing removes the flag only from an entry that carries ``commit`` (any, when None).
    """
    current = _value_of(_args(entry), REVISION_FLAG)
    capability = dict(entry.get("capability") or {})
    overrides = dict(entry.get("overrides") or {})
    if allowed:
        if commit is None or (
            current is not None and current not in (commit, replacing) and _COMMIT.fullmatch(current)
        ):
            return None
        if entry_allows_remote_code(entry) and current == commit:
            return None
        for settings in (capability, overrides):
            if "extra_args" in settings:
                settings["extra_args"] = _without(
                    [str(a) for a in settings["extra_args"] or []], (FLAG, REVISION_FLAG, CODE_REVISION_FLAG)
                )
        overrides["extra_args"] = [
            *(overrides.get("extra_args") or []),
            FLAG,
            f"{REVISION_FLAG}={commit}",
            f"{CODE_REVISION_FLAG}={commit}",
        ]
    else:
        if not entry_allows_remote_code(entry) or (commit is not None and pinned_commit(entry) != commit):
            return None
        for settings in (capability, overrides):
            if "extra_args" in settings:
                settings["extra_args"] = [a for a in settings["extra_args"] or [] if a != FLAG]
    return {**entry, "capability": capability, "overrides": overrides}
