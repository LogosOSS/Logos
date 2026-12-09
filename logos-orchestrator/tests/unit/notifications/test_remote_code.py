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


async def test_a_verdict_is_announced_once_and_again_after_it_was_lifted(emitted):
    service = ModelProfileSyncService()
    verdict = {"calibration_unsupported": True, "calibration_unsupported_reason": REASON, "sync_revision": 4}

    await service._announce_remote_code_verdicts(7, _sample(verdict))
    await service._announce_remote_code_verdicts(7, _sample(verdict))
    assert len(emitted) == 1
    assert emitted[0]["event_key"] == "trust-remote-code:7:acme/custom:4"

    await service._announce_remote_code_verdicts(7, _sample({"sync_revision": 5}))
    await service._announce_remote_code_verdicts(7, _sample({**verdict, "sync_revision": 6}))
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

    await service._announce_remote_code_verdicts(7, _sample(verdict))
    await service._announce_remote_code_verdicts(7, _sample(verdict))
    await service._announce_remote_code_verdicts(7, _sample(verdict))

    assert len(calls) == 2


def test_the_flag_is_set_in_the_overrides_and_removed_from_both_sources():
    plain = {"model_name": "m", "capability": {}, "overrides": {"extra_args": ["--max-num-seqs"]}}
    allowed = remote_code.with_remote_code(plain, True)
    assert allowed["overrides"]["extra_args"] == ["--max-num-seqs", "--trust-remote-code"]
    assert remote_code.with_remote_code(allowed, True) is None
    both = {"capability": {"extra_args": ["--trust-remote-code"]}, "overrides": {"extra_args": ["--trust-remote-code"]}}
    withdrawn = remote_code.with_remote_code(both, False)
    assert withdrawn["capability"]["extra_args"] == [] and withdrawn["overrides"]["extra_args"] == []
    assert remote_code.with_remote_code(plain, False) is None
