import asyncio
import sys

import pytest

from logos.model_profile_sync import ModelProfileSyncService
from logos.node_settings import settings_errors
from logos.notifications import remote_code

sync_mod = sys.modules["logos.model_profile_sync"]
REASON = "requires-trust-remote-code"


def test_only_the_models_own_arguments_allow_custom_code():
    assert remote_code.entry_allows_remote_code(
        {"capability": {}, "overrides": {"extra_args": ["--trust-remote-code"]}}
    )
    assert remote_code.entry_allows_remote_code(
        {"capability": {"extra_args": ["--trust-remote-code"]}, "overrides": {}}
    )
    assert not remote_code.entry_allows_remote_code({"capability": {}, "overrides": {"extra_args": ["--max-num-seqs"]}})
    assert not remote_code.entry_allows_remote_code({"capability": {}, "overrides": {}})


def test_the_verdict_is_recognized_by_its_reason():
    assert remote_code.verdict_is_remote_code(
        {"calibration_unsupported": True, "calibration_unsupported_reason": REASON}
    )
    assert not remote_code.verdict_is_remote_code(
        {"calibration_unsupported": True, "calibration_unsupported_reason": "invalid-repo-id"}
    )
    assert not remote_code.verdict_is_remote_code({"calibration_unsupported_reason": REASON})
    assert not remote_code.verdict_is_remote_code(None)


def test_the_notification_goes_to_the_logos_admins_with_the_model_and_node():
    notification = remote_code.remote_code_notification(7, "node-a", "acme/custom")

    assert notification["notification_type"] == "trust_remote_code_required"
    assert notification["targets"] == [{"kind": "role", "role": "logos_admin"}]
    assert notification["payload"] == {"provider_id": 7, "node": "node-a", "model": "acme/custom"}
    assert "acme/custom" in notification["title"]


def test_the_worker_wide_arguments_refuse_the_flag():
    assert settings_errors({"global_extra_args": ["--trust-remote-code"]})
    assert settings_errors({"global_extra_args": ["--trust-remote-code=true"]})
    assert settings_errors({"global_extra_args": ["--trust_remote_code"]})
    assert settings_errors({"global_extra_args": ["--max-num-seqs", "8"]}) == []


@pytest.fixture
def emitted(monkeypatch):
    calls = []

    async def emit(**kwargs):
        calls.append(kwargs)
        return True

    monkeypatch.setattr(sync_mod, "emit_notification", emit)
    monkeypatch.setattr(sync_mod, "_resolve_provider_name", lambda provider_id: "node-a")
    return calls


def _sample(profile):
    return {"runtime_payload": {"model_profiles": {"acme/custom": profile}}}


async def _announce(service, sample):
    """The announcement goes out in the background: let it finish."""
    await service._announce_remote_code_verdicts(7, sample)
    for _ in range(3):
        await asyncio.sleep(0)


async def test_a_verdict_is_announced_once_and_again_after_it_was_lifted(emitted):
    service = ModelProfileSyncService()
    verdict = {"calibration_unsupported": True, "calibration_unsupported_reason": REASON, "sync_revision": 4}

    await _announce(service, _sample(verdict))
    await _announce(service, _sample(verdict))
    assert len(emitted) == 1
    assert emitted[0]["event_key"] == "trust-remote-code:7:acme/custom:4"

    await _announce(service, _sample({"sync_revision": 5}))
    await _announce(service, _sample({**verdict, "sync_revision": 6}))
    assert [call["event_key"] for call in emitted] == [
        "trust-remote-code:7:acme/custom:4",
        "trust-remote-code:7:acme/custom:6",
    ]


async def test_a_lost_delivery_is_tried_again_with_the_next_status(monkeypatch):
    results = iter([False, True])
    calls = []

    async def emit(**kwargs):
        calls.append(kwargs)
        return next(results)

    monkeypatch.setattr(sync_mod, "emit_notification", emit)
    monkeypatch.setattr(sync_mod, "_resolve_provider_name", lambda provider_id: "node-a")
    service = ModelProfileSyncService()
    verdict = {"calibration_unsupported": True, "calibration_unsupported_reason": REASON, "sync_revision": 1}

    await _announce(service, _sample(verdict))
    await _announce(service, _sample(verdict))
    await _announce(service, _sample(verdict))

    assert len(calls) == 2


async def test_a_slow_application_server_does_not_hold_back_the_writer_of_the_status_samples(monkeypatch):
    release = asyncio.Event()
    calls = []

    async def slow(**kwargs):
        calls.append(kwargs)
        await release.wait()
        return True

    monkeypatch.setattr(sync_mod, "emit_notification", slow)
    monkeypatch.setattr(sync_mod, "_resolve_provider_name", lambda provider_id: "node-a")
    service = ModelProfileSyncService()
    verdict = {"calibration_unsupported": True, "calibration_unsupported_reason": REASON, "sync_revision": 1}

    # Returns while the request is still open, and a second sample does not send a second request.
    await asyncio.wait_for(service._announce_remote_code_verdicts(7, _sample(verdict)), timeout=1)
    await asyncio.wait_for(service._announce_remote_code_verdicts(7, _sample(verdict)), timeout=1)
    await asyncio.sleep(0)
    assert len(calls) == 1 and (7, "acme/custom") in service.remote_code_announcing

    release.set()
    for _ in range(3):
        await asyncio.sleep(0)
    assert (7, "acme/custom") in service.remote_code_announced
    assert not service.remote_code_announcing


SHA = "c" * 40


def test_the_approval_pins_one_commit_and_replaces_other_revisions():
    plain = {"model_name": "m", "capability": {}, "overrides": {"extra_args": ["--max-num-seqs", "--revision=main"]}}
    allowed = remote_code.with_remote_code(plain, True, SHA)
    assert allowed["overrides"]["extra_args"] == [
        "--max-num-seqs",
        "--trust-remote-code",
        f"--revision={SHA}",
        f"--code-revision={SHA}",
    ]
    assert remote_code.pinned_commit(allowed) == SHA
    assert remote_code.with_remote_code(allowed, True, SHA) is None
    assert remote_code.with_remote_code(plain, True) is None


def test_the_bare_flag_does_not_take_the_next_argument_with_it():
    legacy = {
        "model_name": "m",
        "capability": {},
        "overrides": {
            "extra_args": ["--trust-remote-code", "--max-num-seqs", "8", "--revision", "main", "--enforce-eager"]
        },
    }
    allowed = remote_code.with_remote_code(legacy, True, SHA)
    assert allowed["overrides"]["extra_args"] == [
        "--max-num-seqs",
        "8",
        "--enforce-eager",
        "--trust-remote-code",
        f"--revision={SHA}",
        f"--code-revision={SHA}",
    ]


def test_the_approval_is_not_masked_by_the_capability_arguments_of_an_imported_entry():
    imported = {
        "model_name": "m",
        "capability": {"extra_args": ["--max-num-seqs", "8", "--revision=main"], "tensor_parallel_size": 2},
        "overrides": {"extra_args": ["--enforce-eager"]},
    }
    allowed = remote_code.with_remote_code(imported, True, SHA)
    # The worker lets a capability's extra_args mask the overrides', so the approval lives in one place only.
    assert "extra_args" not in allowed["capability"]
    assert allowed["capability"]["tensor_parallel_size"] == 2
    assert allowed["overrides"]["extra_args"] == [
        "--max-num-seqs",
        "8",
        "--trust-remote-code",
        f"--revision={SHA}",
        f"--code-revision={SHA}",
    ]
    assert remote_code.pinned_commit(allowed) == SHA


def test_an_entry_pinned_to_another_commit_is_not_approved_for_this_one():
    other = {"capability": {}, "overrides": {"extra_args": ["--revision", "d" * 40]}}
    assert remote_code.with_remote_code(other, True, SHA) is None


def test_withdrawing_removes_the_flag_only_for_the_commit_it_names():
    allowed = remote_code.with_remote_code({"capability": {}, "overrides": {}}, True, SHA)
    assert remote_code.with_remote_code(allowed, False, "d" * 40) is None
    withdrawn = remote_code.with_remote_code(allowed, False, SHA)
    assert not remote_code.entry_allows_remote_code(withdrawn)
    # The pins stay, but without the flag they approve nothing.
    assert remote_code.pinned_commit(withdrawn) is None
    assert f"--revision={SHA}" in withdrawn["overrides"]["extra_args"]
    assert remote_code.with_remote_code(allowed, False) is not None


def test_an_approval_is_the_flag_with_both_pins_in_the_same_part_of_the_entry():
    other = "d" * 40
    pins = lambda commit: [f"--revision={commit}", f"--code-revision={commit}"]  # noqa: E731
    # The flag and the pins of commit A are in the capability, commit B is pinned in the overrides without the flag:
    # the entry is an approval of A, never of B.
    conflict = {
        "capability": {"extra_args": ["--trust-remote-code", *pins(SHA)]},
        "overrides": {"extra_args": pins(other)},
    }
    assert remote_code.pinned_commit(conflict) == SHA
    # The flag of one part does not take the pins of the other.
    split = {"capability": {"extra_args": ["--trust-remote-code"]}, "overrides": {"extra_args": pins(other)}}
    assert remote_code.pinned_commit(split) is None
    # A pin without its code revision is no approval; neither is a pin without the flag.
    assert (
        remote_code.pinned_commit(
            {"capability": {}, "overrides": {"extra_args": ["--trust-remote-code", f"--revision={SHA}"]}}
        )
        is None
    )
    assert remote_code.pinned_commit({"capability": {}, "overrides": {"extra_args": pins(SHA)}}) is None
    # Where both parts approve, the overrides win.
    both = {
        "capability": {"extra_args": ["--trust-remote-code", *pins(SHA)]},
        "overrides": {"extra_args": ["--trust-remote-code", *pins(other)]},
    }
    assert remote_code.pinned_commit(both) == other


def test_the_flag_needs_a_full_commit_hash_that_the_code_revision_repeats():
    flag = "--trust-remote-code"
    assert remote_code.pin_errors({"capability": {}, "overrides": {"extra_args": []}}) == []
    for revision in ([], ["--revision=main"], ["--revision", SHA[:12]]):
        assert remote_code.pin_errors({"capability": {}, "overrides": {"extra_args": [flag, *revision]}})
    both = [flag, "--revision", SHA, f"--code-revision={SHA}"]
    assert remote_code.pin_errors({"capability": {}, "overrides": {"extra_args": both}}) == []
    mismatch = {"capability": {}, "overrides": {"extra_args": [flag, f"--revision={SHA}", "--code-revision=main"]}}
    assert remote_code.pin_errors(mismatch)


def test_a_code_revision_of_the_model_itself_is_required_whatever_the_worker_wide_arguments_say():
    # The worker puts its worker-wide arguments first, so only the model's own --code-revision can pin the code.
    only_revision = {"capability": {}, "overrides": {"extra_args": ["--trust-remote-code", f"--revision={SHA}"]}}
    assert remote_code.pin_errors(only_revision) == [
        "--trust-remote-code needs --code-revision with the same commit hash as --revision"
    ]


def test_the_underscore_spelling_of_the_flag_is_the_flag():
    entry = {"capability": {}, "overrides": {"extra_args": ["--trust_remote_code", "--revision=main"]}}
    assert remote_code.entry_allows_remote_code(entry)
    assert remote_code.pin_errors(entry)
    pinned = {
        "capability": {},
        "overrides": {"extra_args": ["--trust_remote_code", f"--revision={SHA}", f"--code_revision={SHA}"]},
    }
    assert remote_code.pin_errors(pinned) == []
    assert remote_code.pinned_commit(pinned) == SHA
    withdrawn = remote_code.with_remote_code(pinned, False, SHA)
    assert not remote_code.entry_allows_remote_code(withdrawn)


def test_every_part_that_carries_the_flag_pins_the_commit_itself():
    pin = [f"--revision={SHA}", f"--code-revision={SHA}"]
    # A capability's arguments replace those of the overrides, so a pin in the overrides does not cover its flag.
    capability_flag = {"capability": {"extra_args": ["--trust-remote-code"]}, "overrides": {"extra_args": pin}}
    assert remote_code.pin_errors(capability_flag)
    both = {
        "capability": {"extra_args": ["--trust-remote-code", *pin]},
        "overrides": {"extra_args": ["--trust-remote-code", *pin]},
    }
    assert remote_code.pin_errors(both) == []
