"""The notification that a model needs an admin's approval to run custom code.

vLLM runs the modeling code of some repositories only with ``--trust-remote-code``. Calibration never sets that flag:
the model is marked unsupported, and the Logos admins are told. The approval is the flag in the model's own
configuration; once it is saved, the notification is resolved for every admin.

The approval belongs to the model, not to a worker: saving the flag on one worker puts it into the configuration
of every worker that lists the model, and removing it takes it from all of them.
"""

from __future__ import annotations

from typing import Any

REASON = "requires-trust-remote-code"
FLAG = "--trust-remote-code"
_LOGOS_ADMINS = [{"kind": "role", "role": "logos_admin"}]
_MAX_TITLE_CHARS = 255


def verdict_is_remote_code(profile: Any) -> bool:
    """Whether a worker's profile is marked unsupported because the model needs the flag."""
    return (
        isinstance(profile, dict)
        and bool(profile.get("calibration_unsupported"))
        and profile.get("calibration_unsupported_reason") == REASON
    )


def entry_allows_remote_code(entry: dict[str, Any]) -> bool:
    """Whether the model's own configuration carries the flag; the worker-wide arguments do not count."""
    for source in ("capability", "overrides"):
        args = (entry.get(source) or {}).get("extra_args") or []
        if FLAG in args:
            return True
    return False


def with_remote_code(entry: dict[str, Any], allowed: bool) -> dict[str, Any] | None:
    """The entry with the flag set or removed in its own arguments, or None when it already is so."""
    if entry_allows_remote_code(entry) == allowed:
        return None
    capability = dict(entry.get("capability") or {})
    overrides = dict(entry.get("overrides") or {})
    if allowed:
        overrides["extra_args"] = [*(overrides.get("extra_args") or []), FLAG]
    else:
        for settings in (capability, overrides):
            if "extra_args" in settings:
                settings["extra_args"] = [a for a in settings["extra_args"] or [] if a != FLAG]
    return {**entry, "capability": capability, "overrides": overrides}


def event_key(provider_id: int, model: str, sync_revision: int) -> str:
    """One notification per verdict: the revision changes when the verdict is stored again."""
    return f"trust-remote-code:{provider_id}:{model}:{sync_revision}"


def remote_code_notification(provider_id: int, node: str, model: str) -> dict[str, Any]:
    """The arguments of ``emit_notification`` for a model that waits for approval, addressed to the Logos admins."""
    return {
        "notification_type": "trust_remote_code_required",
        "title": f"{model} needs approval to run custom code"[:_MAX_TITLE_CHARS],
        "body": f"Calibration on {node} stopped. Allow trust_remote_code in the model settings to continue.",
        "payload": {"provider_id": provider_id, "node": node, "model": model},
        "targets": _LOGOS_ADMINS,
    }
