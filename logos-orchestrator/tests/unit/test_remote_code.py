from logos import remote_code
from logos.node_settings import settings_errors


def test_only_the_models_own_arguments_allow_custom_code():
    assert remote_code.entry_allows_remote_code(
        {"capability": {}, "overrides": {"extra_args": ["--trust-remote-code"]}}
    )
    assert remote_code.entry_allows_remote_code(
        {"capability": {"extra_args": ["--trust-remote-code"]}, "overrides": {}}
    )
    assert not remote_code.entry_allows_remote_code({"capability": {}, "overrides": {"extra_args": ["--max-num-seqs"]}})
    assert not remote_code.entry_allows_remote_code({"capability": {}, "overrides": {}})


def test_the_worker_wide_arguments_refuse_the_flag():
    assert settings_errors({"global_extra_args": ["--trust-remote-code"]})
    assert settings_errors({"global_extra_args": ["--trust-remote-code=true"]})
    assert settings_errors({"global_extra_args": ["--trust_remote_code"]})
    assert settings_errors({"global_extra_args": ["--max-num-seqs", "8"]}) == []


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
    assert remote_code.pinned_commit(withdrawn) == SHA
    assert remote_code.with_remote_code(allowed, False) is not None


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
