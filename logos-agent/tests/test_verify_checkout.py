"""Offline compilation cannot borrow credentials or alter the pushed tree."""

from __future__ import annotations

import json
import os
import subprocess
import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parent.parent / "workspace"))

import verify_checkout  # noqa: E402


@pytest.fixture(autouse=True)
def credential_free(monkeypatch):
    for name in (
        "GITHUB_TOKEN",
        "GH_TOKEN",
        "LOGOS_API_KEY",
        "ANTHROPIC_API_KEY",
        "OPENAI_API_KEY",
        "ANTHROPIC_AUTH_TOKEN",
        "LOGOS_SESSION_PHASE",
        "LOGOS_VERIFICATION_SCRATCH_MARKER",
        "LOGOS_VERIFICATION_PATHS",
        "LOGOS_VERIFICATION_TREE",
    ):
        monkeypatch.delenv(name, raising=False)


def test_authoritative_entrypoint_requires_disk_scratch(monkeypatch):
    monkeypatch.setenv("LOGOS_SESSION_PHASE", "verify")
    monkeypatch.setattr(verify_checkout, "candidate_tree", lambda _: pytest.fail("must not read the candidate"))
    assert verify_checkout.main(["logos-webservice"]) == 1


def test_authoritative_temporary_directory_does_not_fall_back(monkeypatch, tmp_path):
    reserved = tmp_path / "reserved"
    elsewhere = tmp_path / "elsewhere"
    elsewhere.mkdir()
    monkeypatch.setenv("LOGOS_SESSION_PHASE", "verify")
    monkeypatch.setattr(verify_checkout, "SCRATCH_ROOT", reserved)
    monkeypatch.setenv("TMPDIR", str(elsewhere))
    with pytest.raises(FileNotFoundError):
        verify_checkout._scratch_directory("verify-")
    assert not list(elsewhere.iterdir())
    reserved.mkdir()
    with verify_checkout._scratch_directory("verify-") as scratch:
        assert Path(scratch).parent == reserved
    environment = verify_checkout._environment(tmp_path)
    assert environment["TMPDIR"] == str(reserved)
    assert environment["JAVA_TOOL_OPTIONS"] == f"-Djava.io.tmpdir={reserved}"


def test_rejects_a_wrong_daemon_bind_before_reading_the_candidate(monkeypatch, tmp_path):
    monkeypatch.setenv("LOGOS_SESSION_PHASE", "verify")
    monkeypatch.setenv("LOGOS_VERIFICATION_SCRATCH_MARKER", "a" * 64)
    monkeypatch.setattr(verify_checkout, "SCRATCH_ROOT", tmp_path)
    monkeypatch.setattr(verify_checkout, "candidate_tree", lambda _: pytest.fail("must not read the candidate"))
    assert verify_checkout.main(["logos-webservice"]) == 1
    unrelated = tmp_path / "unrelated"
    unrelated.write_text("a" * 64)
    (tmp_path / ".logos-verifier-scratch").symlink_to(unrelated)
    assert verify_checkout.main(["logos-webservice"]) == 1


def test_selects_both_services_for_renamed_or_deleted_paths():
    assert verify_checkout.selected_services(
        [
            "docs/guide.md",
            "logos-ui/src/deleted.ts",
            "logos-webservice/src/test/NewTest.java",
            "logos-ui/package-lock.json",
        ]
    ) == ["logos-webservice", "logos-ui"]
    assert verify_checkout.selected_services(["logos-ui-other/file.ts", "logos-agent/workspace/run_session.py"]) == []


@pytest.mark.parametrize("path", ["../logos-ui/file.ts", "/logos-ui/file.ts", "logos-ui/../file", "", 3, "bad\0path"])
def test_rejects_invalid_changed_paths(path):
    with pytest.raises(ValueError):
        verify_checkout.selected_services([path])


@pytest.mark.parametrize("name", ["GITHUB_TOKEN", "GH_TOKEN", "LOGOS_API_KEY", "ANTHROPIC_AUTH_TOKEN"])
def test_refuses_credentials_before_starting_builds(monkeypatch, name):
    monkeypatch.setenv(name, "must-not-reach-build-code")
    monkeypatch.setattr(verify_checkout, "verify_service", lambda *args: pytest.fail("build must not start"))
    assert verify_checkout.main(["logos-webservice"]) == 1


@pytest.mark.parametrize("phase", ["prepare", "snapshot", "finalize", "ssh-trust"])
def test_refuses_credentialed_helper_phase(monkeypatch, phase):
    monkeypatch.setenv("LOGOS_SESSION_PHASE", phase)
    assert verify_checkout.main(["logos-ui"]) == 1


def test_agent_gateway_placeholder_is_not_a_reusable_credential(monkeypatch):
    monkeypatch.setenv("ANTHROPIC_AUTH_TOKEN", "injected-by-logos-agent-gateway")
    verify_checkout.require_credential_free()


@pytest.mark.parametrize("value", [None, "{}", '"logos-ui"', "invalid", '["../logos-ui"]'])
def test_absent_or_malformed_runner_paths_fail_closed(monkeypatch, value):
    if value is not None:
        monkeypatch.setenv("LOGOS_VERIFICATION_PATHS", value)
    assert verify_checkout.main([]) == 1


def test_reports_both_checks_when_one_fails(monkeypatch, capsys):
    visited = []

    def verify(service, *args):
        visited.append(service)
        if service == "logos-webservice":
            raise subprocess.CalledProcessError(1, ["mvn", "test-compile"])

    monkeypatch.setenv("LOGOS_VERIFICATION_PATHS", json.dumps(["logos-webservice/pom.xml", "logos-ui/src/main.ts"]))
    monkeypatch.setattr(verify_checkout, "verify_service", verify)
    monkeypatch.setattr(verify_checkout, "candidate_tree", lambda _: "a" * 40)
    assert verify_checkout.main([]) == 1
    assert visited == ["logos-webservice", "logos-ui"]
    captured = capsys.readouterr()
    assert "FAILED logos-webservice" in captured.err
    assert "PASSED logos-ui" in captured.out


def test_unrelated_changes_have_explicit_no_compile_selection(monkeypatch, capsys):
    monkeypatch.setenv("LOGOS_VERIFICATION_PATHS", '["logos-agent/app/sessions.py"]')
    monkeypatch.setattr(verify_checkout, "candidate_tree", lambda _: "a" * 40)
    assert verify_checkout.main([]) == 0
    assert "no compile check selected" in capsys.readouterr().out


def _inputs(tmp_path, service):
    checkout = tmp_path / "repo"
    source = checkout / service
    source.mkdir(parents=True)
    (source / "source.txt").write_text("source to verify")
    (source / "target").mkdir()
    (source / "target" / "stale.class").write_text("stale")
    (checkout / ".gitignore").write_text("target/\nnode_modules/\n.mvn/\n")
    _git(checkout, "init", "--quiet")
    _git(checkout, "config", "user.name", "Verification test")
    _git(checkout, "config", "user.email", "verification@example.invalid")
    _commit(checkout)
    cache = tmp_path / "cache"
    (cache / "maven-repository").mkdir(parents=True)
    (cache / "npm-cache").mkdir()
    return checkout, source, cache


def _git(checkout, *args):
    return subprocess.run(
        ["git", "-C", str(checkout), *args], check=True, capture_output=True, text=True
    ).stdout.strip()


def _commit(checkout):
    _git(checkout, "add", "--all")
    _git(checkout, "commit", "--quiet", "-m", "Candidate")
    return _git(checkout, "rev-parse", "HEAD^{tree}")


def test_maven_compiles_tests_offline_in_private_copy(tmp_path, monkeypatch):
    checkout, source, cache = _inputs(tmp_path, "logos-webservice")
    (source / "src" / "target").mkdir(parents=True)
    (source / "src" / "target" / "Target.java").write_text("class Target {}")
    _git(checkout, "add", "--force", "logos-webservice/src/target/Target.java")
    tree = _commit(checkout)
    calls = []
    monkeypatch.setenv("MAVEN_OPTS", "-Dpoisoned=true")
    monkeypatch.setenv("GIT_ASKPASS", "/workspace/planted-helper")

    def run(command, cwd, env):
        calls.append(command)
        assert cwd != source
        assert (cwd / "source.txt").read_text() == "source to verify"
        assert not (cwd / "target").exists()
        assert (cwd / "src" / "target" / "Target.java").is_file()
        assert env["MAVEN_OPTS"] == f"-Duser.home={env['HOME']}"
        assert "GIT_ASKPASS" not in env
        assert "ANTHROPIC_BASE_URL" not in env
        assert Path(env["HOME"]).is_dir()
        (cwd / "source.txt").write_text("plugin changed the copy")

    monkeypatch.setattr(verify_checkout, "_run", run)
    verify_checkout.verify_service("logos-webservice", checkout, cache, tree)
    assert calls[0][0] == "mvn"
    assert "--offline" in calls[0]
    assert calls[0][-1] == "test-compile"
    assert (source / "source.txt").read_text() == "source to verify"


def test_ui_reinstalls_locked_dependencies_then_builds_and_tests(tmp_path, monkeypatch):
    checkout, source, cache = _inputs(tmp_path, "logos-ui")
    (source / "node_modules").mkdir()
    (source / "node_modules" / "stale.js").write_text("stale")
    calls = []

    def run(command, cwd, env):
        assert not (cwd / "node_modules" / "stale.js").exists()
        calls.append(command)

    monkeypatch.setattr(verify_checkout, "_run", run)
    verify_checkout.verify_service("logos-ui", checkout, cache, _git(checkout, "rev-parse", "HEAD^{tree}"))
    assert calls[0][:3] == ["npm", "ci", "--offline"]
    assert calls[1][-3:] == ["build", "--configuration", "production"]
    assert calls[2][-2:] == ["test", "--watch=false"]


def test_cache_miss_is_a_failure_not_a_skipped_check(tmp_path, monkeypatch):
    checkout, _, _ = _inputs(tmp_path, "logos-ui")
    monkeypatch.setattr(verify_checkout, "CHECKOUT", checkout)
    monkeypatch.setattr(verify_checkout, "CACHE", tmp_path / "missing-cache")
    assert verify_checkout.main(["logos-ui"]) == 1


def test_deleted_service_fails_explicitly(tmp_path, monkeypatch):
    monkeypatch.setattr(verify_checkout, "CHECKOUT", tmp_path)
    assert verify_checkout.main(["logos-webservice"]) == 1


def test_linked_service_directory_is_rejected(tmp_path):
    _git(tmp_path, "init", "--quiet")
    elsewhere = tmp_path / "elsewhere"
    elsewhere.mkdir()
    (tmp_path / "logos-ui").symlink_to(elsewhere, target_is_directory=True)
    _git(tmp_path, "add", "logos-ui")
    tree = _git(tmp_path, "write-tree")
    with pytest.raises(RuntimeError, match="symlink leaves"):
        verify_checkout.verify_service("logos-ui", tmp_path, tmp_path, tree)


def test_actual_failed_process_propagates(tmp_path):
    with pytest.raises(subprocess.CalledProcessError):
        verify_checkout._run([sys.executable, "-c", "raise SystemExit(2)"], tmp_path, dict(os.environ))


def _cgroup(tmp_path, monkeypatch, *, oom_kill=0, pids_max=0):
    root = tmp_path / "cgroup"
    root.mkdir(exist_ok=True)
    (root / "memory.events").write_text(f"low 0\nhigh 0\nmax 9\noom 3\noom_kill {oom_kill}\n")
    (root / "pids.events").write_text(f"max {pids_max}\n")
    (root / "memory.peak").write_text(f"{4095 * 1024 * 1024}\n")
    (root / "memory.max").write_text(f"{4096 * 1024 * 1024}\n")
    (root / "pids.max").write_text("512\n")
    monkeypatch.setattr(verify_checkout, "CGROUP", root)
    return root


def test_killed_process_is_reported_as_interrupted_with_the_container_limits(tmp_path, monkeypatch):
    _cgroup(tmp_path, monkeypatch)
    script = "import os, signal; os.kill(os.getpid(), signal.SIGKILL)"
    with pytest.raises(verify_checkout.Interrupted) as raised:
        verify_checkout._run([sys.executable, "-c", script], tmp_path, dict(os.environ))
    message = str(raised.value)
    assert "stopped by SIGKILL" in message
    assert "no memory or process limit event (memory peak 4095 MiB of 4096 MiB)" in message
    assert "not a compile or test result" in message


def test_memory_limit_kill_of_a_child_is_interrupted_even_with_an_ordinary_exit_status(tmp_path, monkeypatch):
    root = _cgroup(tmp_path, monkeypatch)
    # A shell reports its killed child as exit status 137, not as a signal.
    script = f"open({str(root / 'memory.events')!r}, 'w').write('oom_kill 2\\n'); raise SystemExit(137)"
    with pytest.raises(
        verify_checkout.Interrupted, match=r"exit status 137 .* killed 2 process\(es\) at the container"
    ):
        verify_checkout._run([sys.executable, "-c", script], tmp_path, dict(os.environ))


def test_kill_far_below_the_container_limit_is_attributed_to_the_host(tmp_path, monkeypatch):
    root = _cgroup(tmp_path, monkeypatch)
    (root / "memory.peak").write_text(f"{1900 * 1024 * 1024}\n")
    script = (
        f"open({str(root / 'memory.events')!r}, 'w').write('oom_kill 1\\n');"
        "import os, signal; os.kill(os.getpid(), signal.SIGKILL)"
    )
    with pytest.raises(verify_checkout.Interrupted, match="host was out of memory .memory peak 1900 MiB of 4096 MiB"):
        verify_checkout._run([sys.executable, "-c", script], tmp_path, dict(os.environ))


def test_refused_process_is_named_when_a_command_is_killed(tmp_path, monkeypatch):
    root = _cgroup(tmp_path, monkeypatch)
    script = (
        f"open({str(root / 'pids.events')!r}, 'w').write('max 4\\n');"
        "import os, signal; os.kill(os.getpid(), signal.SIGKILL)"
    )
    with pytest.raises(verify_checkout.Interrupted, match="container process limit of 512 was reached"):
        verify_checkout._run([sys.executable, "-c", script], tmp_path, dict(os.environ))


def test_refused_process_with_an_ordinary_exit_status_is_interrupted(tmp_path, monkeypatch):
    root = _cgroup(tmp_path, monkeypatch)
    script = f"open({str(root / 'pids.events')!r}, 'w').write('max 1\\n'); raise SystemExit(1)"
    with pytest.raises(
        verify_checkout.Interrupted, match="exit status 1 .* container process limit of 512 was reached"
    ):
        verify_checkout._run([sys.executable, "-c", script], tmp_path, dict(os.environ))


def test_ordinary_failure_stays_a_result_where_limit_counters_predate_the_command(tmp_path, monkeypatch):
    _cgroup(tmp_path, monkeypatch, oom_kill=5, pids_max=7)
    with pytest.raises(subprocess.CalledProcessError):
        verify_checkout._run([sys.executable, "-c", "raise SystemExit(2)"], tmp_path, dict(os.environ))


def _main_with(monkeypatch, outcomes):
    def verify(service, *args):
        if outcomes[service]:
            raise outcomes[service]

    monkeypatch.setenv("LOGOS_VERIFICATION_PATHS", json.dumps(["logos-webservice/pom.xml", "logos-ui/src/main.ts"]))
    monkeypatch.setattr(verify_checkout, "verify_service", verify)
    monkeypatch.setattr(verify_checkout, "candidate_tree", lambda _: "a" * 40)
    return verify_checkout.main([])


def test_interrupted_check_has_its_own_exit_status(monkeypatch, capsys):
    outcomes = {"logos-webservice": None, "logos-ui": verify_checkout.Interrupted("node stopped by SIGKILL")}
    assert _main_with(monkeypatch, outcomes) == verify_checkout.INTERRUPTED == 75
    captured = capsys.readouterr()
    assert "[verify] INTERRUPTED logos-ui: node stopped by SIGKILL" in captured.err
    assert "FAILED" not in captured.err


def test_ordinary_failure_outranks_an_interrupted_check(monkeypatch):
    outcomes = {
        "logos-webservice": subprocess.CalledProcessError(1, ["mvn", "test-compile"]),
        "logos-ui": verify_checkout.Interrupted("node stopped by SIGKILL"),
    }
    assert _main_with(monkeypatch, outcomes) == 1


def test_interrupted_repository_command_has_the_interrupted_exit_status(monkeypatch, capsys):
    def interrupted(*_args):
        raise verify_checkout.Interrupted("/bin/sh failed with exit status 137")

    monkeypatch.setenv("LOGOS_VERIFICATION_PATHS", "[]")
    monkeypatch.setenv("LOGOS_VERIFICATION_MODE", "repository")
    monkeypatch.setenv("LOGOS_VERIFICATION_COMMAND", "make test")
    monkeypatch.setattr(verify_checkout, "candidate_tree", lambda _: "a" * 40)
    monkeypatch.setattr(verify_checkout, "verify_repository", interrupted)
    assert verify_checkout.main([]) == 75
    assert "[verify] INTERRUPTED: /bin/sh failed" in capsys.readouterr().err


def test_ignored_maven_config_and_working_edits_cannot_change_verified_candidate(tmp_path, monkeypatch):
    checkout, source, cache = _inputs(tmp_path, "logos-webservice")
    tree = _git(checkout, "rev-parse", "HEAD^{tree}")
    (source / "source.txt").write_text("different working file")
    (source / ".mvn").mkdir()
    (source / ".mvn" / "maven.config").write_text("-Dmaven.main.skip=true\n-Dmaven.test.skip=true\n")
    original_index = (checkout / ".git" / "index").read_bytes()
    checked = []

    def compile_candidate(command, cwd, env):
        assert not (cwd / ".mvn" / "maven.config").exists()
        assert (cwd / "source.txt").read_text() == "source to verify"
        checked.append(cwd)
        raise subprocess.CalledProcessError(1, command)

    monkeypatch.setenv("LOGOS_SESSION_PHASE", "verify")
    monkeypatch.setenv("LOGOS_VERIFICATION_TREE", tree)
    monkeypatch.setattr(verify_checkout, "require_scratch_identity", lambda: None)
    monkeypatch.setattr(verify_checkout, "SCRATCH_ROOT", tmp_path)
    monkeypatch.setenv("LOGOS_VERIFICATION_PATHS", '["logos-webservice/source.txt"]')
    monkeypatch.setattr(verify_checkout, "CHECKOUT", checkout)
    monkeypatch.setattr(verify_checkout, "CACHE", cache)
    monkeypatch.setattr(verify_checkout, "_run", compile_candidate)
    assert verify_checkout.main([]) == 1
    assert len(checked) == 1
    assert (checkout / ".git" / "index").read_bytes() == original_index


def test_export_ignore_does_not_omit_tracked_sources(tmp_path):
    checkout, _, _ = _inputs(tmp_path, "logos-webservice")
    (checkout / ".gitattributes").write_text("logos-webservice/source.txt export-ignore\n")
    tree = _commit(checkout)
    scratch = tmp_path / "export"
    scratch.mkdir()
    destination = scratch / "repo"
    verify_checkout.export_candidate(checkout, destination, tree, scratch)
    assert (destination / "logos-webservice" / "source.txt").read_text() == "source to verify"


def test_uncommitted_attributes_cannot_transform_exported_sources(tmp_path):
    checkout, _, _ = _inputs(tmp_path, "logos-webservice")
    tree = _git(checkout, "rev-parse", "HEAD^{tree}")
    (checkout / ".gitattributes").write_text("* working-tree-encoding=UTF-16LE\n")
    scratch = tmp_path / "export"
    scratch.mkdir()
    destination = scratch / "repo"
    verify_checkout.export_candidate(checkout, destination, tree, scratch)
    assert (destination / "logos-webservice" / "source.txt").read_text() == "source to verify"


@pytest.mark.parametrize("tree", [None, "HEAD", "-a", "12345", "f" * 40, "a" * 64])
def test_authoritative_check_requires_an_existing_tree(tmp_path, monkeypatch, tree):
    checkout, _, _ = _inputs(tmp_path, "logos-ui")
    monkeypatch.setenv("LOGOS_SESSION_PHASE", "verify")
    monkeypatch.setenv("LOGOS_VERIFICATION_PATHS", '["logos-ui/source.txt"]')
    monkeypatch.setattr(verify_checkout, "require_scratch_identity", lambda: None)
    monkeypatch.setattr(verify_checkout, "SCRATCH_ROOT", tmp_path)
    if tree is not None:
        monkeypatch.setenv("LOGOS_VERIFICATION_TREE", tree)
    monkeypatch.setattr(verify_checkout, "CHECKOUT", checkout)
    monkeypatch.setattr(verify_checkout, "verify_service", lambda *args: pytest.fail("invalid tree reached build"))
    assert verify_checkout.main([]) == 1


def test_commit_object_is_not_accepted_as_a_tree(tmp_path, monkeypatch):
    checkout, _, _ = _inputs(tmp_path, "logos-ui")
    monkeypatch.setenv("LOGOS_SESSION_PHASE", "verify")
    monkeypatch.setattr(verify_checkout, "SCRATCH_ROOT", tmp_path)
    monkeypatch.setenv("LOGOS_VERIFICATION_TREE", _git(checkout, "rev-parse", "HEAD"))
    with pytest.raises(ValueError, match="tree object"):
        verify_checkout.candidate_tree(checkout)


def test_manual_candidate_includes_unstaged_edits_and_new_files_without_changing_index(tmp_path):
    checkout, source, _ = _inputs(tmp_path, "logos-ui")
    (source / "source.txt").write_text("manual edit")
    (source / "new.ts").write_text("export const value = 1;")
    original_index = (checkout / ".git" / "index").read_bytes()
    tree = verify_checkout.candidate_tree(checkout)
    assert _git(checkout, "show", f"{tree}:logos-ui/source.txt") == "manual edit"
    assert _git(checkout, "show", f"{tree}:logos-ui/new.ts") == "export const value = 1;"
    assert (checkout / ".git" / "index").read_bytes() == original_index


def test_export_rejects_symlink_back_into_ignored_working_files(tmp_path):
    checkout, source, cache = _inputs(tmp_path, "logos-webservice")
    (source / "external").symlink_to(source / "target", target_is_directory=True)
    tree = _commit(checkout)
    with pytest.raises(RuntimeError, match="symlink leaves the exported tree"):
        verify_checkout.verify_service("logos-webservice", checkout, cache, tree)


def test_export_keeps_internal_symlinks(tmp_path):
    checkout, source, _ = _inputs(tmp_path, "logos-ui")
    (source / "alias.txt").symlink_to("source.txt")
    tree = _commit(checkout)
    scratch = tmp_path / "export"
    scratch.mkdir()
    destination = scratch / "repo"
    verify_checkout.export_candidate(checkout, destination, tree, scratch)
    assert (destination / "logos-ui" / "alias.txt").read_text() == "source to verify"


def test_git_export_supports_worktree_git_files(tmp_path):
    checkout, _, _ = _inputs(tmp_path, "logos-ui")
    linked = tmp_path / "linked"
    _git(checkout, "worktree", "add", "--detach", str(linked), "HEAD")
    assert (linked / ".git").is_file()
    tree = _git(linked, "rev-parse", "HEAD^{tree}")
    scratch = tmp_path / "export"
    scratch.mkdir()
    destination = scratch / "repo"
    verify_checkout.export_candidate(linked, destination, tree, scratch)
    assert (destination / "logos-ui" / "source.txt").read_text() == "source to verify"


def test_checkout_symlink_is_rejected(tmp_path):
    checkout, _, _ = _inputs(tmp_path, "logos-ui")
    link = tmp_path / "linked"
    link.symlink_to(checkout, target_is_directory=True)
    with pytest.raises(RuntimeError, match="checkout must be a directory"):
        verify_checkout.candidate_tree(link)


def test_repository_command_uses_exported_candidate_and_scratch_home(monkeypatch, tmp_path):
    calls = []

    def export(checkout, destination, tree, scratch):
        assert checkout == tmp_path
        assert tree == "a" * 40
        destination.mkdir()
        (destination / "candidate.txt").write_text("candidate")

    def run(command, directory, environment):
        calls.append(command)
        assert directory != tmp_path
        assert (directory / "candidate.txt").read_text() == "candidate"
        assert Path(environment["HOME"]).parent == directory.parent
        assert "GITHUB_TOKEN" not in environment
        assert "LOGOS_API_KEY" not in environment
        (directory / "candidate.txt").write_text("build may edit the disposable copy")

    monkeypatch.setattr(verify_checkout, "export_candidate", export)
    monkeypatch.setattr(verify_checkout, "_run", run)
    monkeypatch.setattr(verify_checkout, "CACHE", tmp_path / "empty-cache")
    verify_checkout.verify_repository("make check && make build", tmp_path, "a" * 40)
    assert calls == [["/bin/sh", "-ec", "make check && make build"]]
    assert not (tmp_path / "candidate.txt").exists()


@pytest.mark.parametrize("command", ["", "   ", "bad\0command", "x" * 4001])
def test_repository_verification_requires_a_valid_command(command, tmp_path):
    with pytest.raises(ValueError, match="build and test command"):
        verify_checkout.verify_repository(command, tmp_path, "a" * 40)


def test_repository_mode_does_not_skip_unfamiliar_project_paths(monkeypatch):
    from unittest.mock import Mock

    monkeypatch.setenv("LOGOS_VERIFICATION_PATHS", '["src/main.rs"]')
    monkeypatch.setenv("LOGOS_VERIFICATION_MODE", "repository")
    monkeypatch.setenv("LOGOS_VERIFICATION_COMMAND", "cargo test --offline")
    monkeypatch.setattr(verify_checkout, "candidate_tree", lambda _: "a" * 40)
    verify = Mock()
    monkeypatch.setattr(verify_checkout, "verify_repository", verify)
    assert verify_checkout.main([]) == 0
    verify.assert_called_once_with("cargo test --offline", verify_checkout.CHECKOUT, "a" * 40)


def test_repository_command_failure_fails_verification(monkeypatch):
    from unittest.mock import Mock

    monkeypatch.setenv("LOGOS_VERIFICATION_PATHS", '["src/main.rs"]')
    monkeypatch.setenv("LOGOS_VERIFICATION_MODE", "repository")
    monkeypatch.setenv("LOGOS_VERIFICATION_COMMAND", "cargo test --offline")
    monkeypatch.setattr(verify_checkout, "candidate_tree", lambda _: "a" * 40)
    monkeypatch.setattr(verify_checkout, "verify_repository", Mock(side_effect=RuntimeError("compiler failed")))
    assert verify_checkout.main([]) == 1
