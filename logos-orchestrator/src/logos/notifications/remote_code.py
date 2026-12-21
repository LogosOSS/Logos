"""The notification that a model needs an admin's approval to run custom code.

vLLM runs the modeling code of some repositories only with ``--trust-remote-code``. Calibration never sets that flag:
the model is marked unsupported, and the Logos admins are told. The approval is the flag in the model's own
configuration; once it is saved, the notification is resolved for every admin.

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
_LOGOS_ADMINS = [{"kind": "role", "role": "logos_admin"}]
_MAX_TITLE_CHARS = 255


def _flag(arg: str) -> str:
    """An option as vLLM's parser reads it: ``--trust_remote_code`` and ``--trust-remote-code`` are the same."""
    if not arg.startswith("--"):
        return arg
    name, equals, value = arg.partition("=")
    return name.replace("_", "-") + equals + value


def verdict_is_remote_code(profile: Any) -> bool:
    """Whether a worker's profile is marked unsupported because the model needs the flag."""
    return (
        isinstance(profile, dict)
        and bool(profile.get("calibration_unsupported"))
        and profile.get("calibration_unsupported_reason") == REASON
    )


def entry_allows_remote_code(entry: dict[str, Any]) -> bool:
    """Whether the model's own configuration carries the flag; the worker-wide arguments do not count."""
    return any(FLAG in _source_flags(entry, source) for source in _SOURCES)


_SOURCES = ("capability", "overrides")


def _source_args(entry: dict[str, Any], source: str) -> list[str]:
    """The extra arguments one part of the entry carries."""
    return [str(a) for a in (entry.get(source) or {}).get("extra_args") or []]


def _source_flags(entry: dict[str, Any], source: str) -> list[str]:
    """The same arguments with the option names the way the parser reads them."""
    return [_flag(arg) for arg in _source_args(entry, source)]


def _args(entry: dict[str, Any]) -> list[str]:
    """The extra arguments of the entry; the overrides come after the capability and win."""
    return [arg for source in _SOURCES for arg in _source_args(entry, source)]


def _value_of(args: list[str], flag: str) -> str | None:
    """The value of a flag spelled ``flag value`` or ``flag=value``; the last occurrence wins."""
    value: str | None = None
    for index, arg in enumerate(args):
        name = _flag(arg)
        if name == flag and index + 1 < len(args):
            value = args[index + 1]
        elif name.startswith(flag + "="):
            value = arg.split("=", 1)[1]
    return value


def _without(args: list[str], valued: tuple[str, ...], bare: tuple[str, ...] = ()) -> list[str]:
    """The arguments without the given flags; only a ``valued`` flag takes the argument after it with it."""
    kept: list[str] = []
    skip = False
    for arg in args:
        name = _flag(arg)
        if skip:
            skip = False
        elif name in valued:
            skip = True
        elif name not in bare and not any(name.startswith(flag + "=") for flag in valued):
            kept.append(arg)
    return kept


def arguments_changed(entry: dict[str, Any], previous: dict[str, Any] | None) -> bool:
    """Whether the extra arguments of the entry differ from the stored ones; a new entry has changed them."""
    if previous is None:
        return True
    return any(_source_args(entry, source) != _source_args(previous, source) for source in _SOURCES)


def approval_changed(entry: dict[str, Any], previous: dict[str, Any] | None) -> bool:
    """Whether the entry allows custom code where the stored one did not, or for another commit."""
    if previous is None or not entry_allows_remote_code(previous):
        return True
    return pinned_commit(entry) != pinned_commit(previous)


def is_commit(value: str) -> bool:
    """Whether the value is a full commit hash."""
    return bool(_COMMIT.fullmatch(value))


def pinned_commit(entry: dict[str, Any]) -> str | None:
    """The commit the entry is approved for; None when no part of it approves one.

    An approval is the flag together with ``--revision`` and an equal ``--code-revision``, all three in the
    arguments of the same part of the entry. The flag of one part never takes the pin of another: a capability
    that allows commit A next to overrides that pin commit B is an approval of A. The overrides come first, as they
    win.
    """
    for source in reversed(_SOURCES):
        args = _source_args(entry, source)
        if FLAG not in [_flag(arg) for arg in args]:
            continue
        revision = _value_of(args, REVISION_FLAG)
        if revision is not None and _COMMIT.fullmatch(revision) and _value_of(args, CODE_REVISION_FLAG) == revision:
            return revision
    return None


def pin_errors(entry: dict[str, Any]) -> list[str]:
    """Why the flag of the entry is not an approval of one commit; empty when it is or the flag is absent.

    Every part of the entry that carries the flag must pin the commit in its own arguments, as ``--revision`` and
    as ``--code-revision``: the worker puts its worker-wide arguments before them, and a capability's arguments
    replace those of the overrides, so a pin elsewhere, or none, would let another revision run.
    """
    errors: list[str] = []
    for source in _SOURCES:
        if FLAG not in _source_flags(entry, source):
            continue
        args = _source_args(entry, source)
        revision = _value_of(args, REVISION_FLAG)
        code_revision = _value_of(args, CODE_REVISION_FLAG)
        if revision is None or not _COMMIT.fullmatch(revision):
            message = f"{FLAG} needs {REVISION_FLAG} with the full 40-character commit hash that was reviewed"
        elif code_revision != revision:
            message = f"{FLAG} needs {CODE_REVISION_FLAG} with the same commit hash as {REVISION_FLAG}"
        else:
            continue
        if message not in errors:
            errors.append(message)
    return errors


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
        # The worker lets a capability's own ``extra_args`` mask those of the overrides, so the arguments that are in
        # effect move to the overrides and the masking key goes: the approval must reach calibration and the lane.
        effective = capability["extra_args"] if "extra_args" in capability else overrides.get("extra_args")
        capability.pop("extra_args", None)
        overrides["extra_args"] = [
            *_without([str(a) for a in effective or []], (REVISION_FLAG, CODE_REVISION_FLAG), (FLAG,)),
            FLAG,
            f"{REVISION_FLAG}={commit}",
            f"{CODE_REVISION_FLAG}={commit}",
        ]
    else:
        if not entry_allows_remote_code(entry) or (commit is not None and pinned_commit(entry) != commit):
            return None
        for settings in (capability, overrides):
            if "extra_args" in settings:
                settings["extra_args"] = [a for a in settings["extra_args"] or [] if _flag(str(a)) != FLAG]
    return {**entry, "capability": capability, "overrides": overrides}


def update_event_key(model: str, latest: str) -> str:
    """One notice per model and newest commit, however often the check runs."""
    return f"trust-remote-code-update:{model}:{latest}"


def update_notification(provider_id: int, node: str, model: str, pinned: str, latest: str) -> dict[str, Any]:
    """The arguments of ``emit_notification`` for an approved model whose repository has a newer commit."""
    return {
        "notification_type": "trust_remote_code_update",
        "title": f"{model} has a newer commit"[:_MAX_TITLE_CHARS],
        "body": (
            f"{node} runs commit {pinned[:12]}, the newest is {latest[:12]}. "
            "Review the changes and approve the new commit, or leave the pinned one."
        ),
        "payload": {"provider_id": provider_id, "node": node, "model": model, "pinned": pinned, "latest": latest},
        "targets": _LOGOS_ADMINS,
    }


def event_key(provider_id: int, model: str, sync_revision: int) -> str:
    """One notification per verdict: the revision changes when the verdict is stored again."""
    return f"trust-remote-code:{provider_id}:{model}:{sync_revision}"


def remote_code_notification(provider_id: int, node: str, model: str) -> dict[str, Any]:
    """The arguments of ``emit_notification`` for a model that waits for approval, addressed to the Logos admins."""
    return {
        "notification_type": "trust_remote_code_required",
        "title": f"{model} needs approval to run custom code"[:_MAX_TITLE_CHARS],
        "body": f"Calibration on {node} stopped. Review the code, then allow it for one commit in the model settings.",
        "payload": {"provider_id": provider_id, "node": node, "model": model},
        "targets": _LOGOS_ADMINS,
    }
