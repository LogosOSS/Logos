from logos import remote_code


def test_only_the_models_own_arguments_allow_custom_code():
    assert remote_code.entry_allows_remote_code(
        {"capability": {}, "overrides": {"extra_args": ["--trust-remote-code"]}}
    )
    assert remote_code.entry_allows_remote_code(
        {"capability": {"extra_args": ["--trust-remote-code"]}, "overrides": {}}
    )
    assert not remote_code.entry_allows_remote_code({"capability": {}, "overrides": {"extra_args": ["--max-num-seqs"]}})
    assert not remote_code.entry_allows_remote_code({"capability": {}, "overrides": {}})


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
    assert remote_code.pin_errors({"capability": {}, "overrides": {"extra_args": [flag, "--revision", SHA]}}) == []
    mismatch = {"capability": {}, "overrides": {"extra_args": [flag, f"--revision={SHA}", "--code-revision=main"]}}
    assert remote_code.pin_errors(mismatch)
