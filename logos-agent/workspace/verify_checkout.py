#!/usr/bin/env python3
"""Compile changed Java/Angular services in a credential-free container.

The runner supplies changed paths from its trusted Git snapshot and reads the
container exit status. The checkout is mounted read-only; repository build
code executes only against a disposable copy with private dependency caches.
An agent can also invoke this script with service names before finishing.
"""

from __future__ import annotations

import json
import os
import re
import shutil
import signal
import stat
import subprocess
import sys
import tempfile
import time
from pathlib import Path, PurePosixPath

CHECKOUT = Path("/workspace/repo")
CACHE = Path("/opt/logos-verification")
WORKSPACE_CACHE = Path("/cache")
SCRATCH_ROOT = Path("/logos-verifier-scratch")
SERVICES = ("logos-webservice", "logos-ui")
COMMAND_TIMEOUT = 1800
CGROUP = Path("/sys/fs/cgroup")
# sysexits.h EX_TEMPFAIL: a check did not finish because its container hit a
# resource limit. The runner repeats such a check; it says nothing about the tree.
INTERRUPTED = 75


class Interrupted(RuntimeError):
    """A check was stopped by a signal or a container limit before it could finish."""


def selected_services(paths: list[str]) -> list[str]:
    """Select supported services without interpreting paths as commands."""
    selected = set()
    for value in paths:
        if not isinstance(value, str) or "\0" in value:
            raise ValueError("verification paths must be strings without NUL bytes")
        path = PurePosixPath(value)
        if path.is_absolute() or ".." in path.parts or not path.parts:
            raise ValueError("verification paths must be repository-relative")
        if path.parts[0] in SERVICES:
            selected.add(path.parts[0])
    return [service for service in SERVICES if service in selected]


def require_credential_free() -> None:
    """Refuse accidental use in a credential-bearing helper phase."""
    for name in ("GITHUB_TOKEN", "GH_TOKEN", "LOGOS_API_KEY", "ANTHROPIC_API_KEY", "OPENAI_API_KEY"):
        if os.environ.get(name):
            raise RuntimeError(f"verification refuses an environment containing {name}")
    auth = os.environ.get("ANTHROPIC_AUTH_TOKEN", "")
    if auth and auth != "injected-by-logos-agent-gateway":
        raise RuntimeError("verification refuses an environment containing ANTHROPIC_AUTH_TOKEN")
    if os.environ.get("LOGOS_SESSION_PHASE") in ("prepare", "snapshot", "finalize", "ssh-trust"):
        raise RuntimeError("verification cannot execute in a trusted helper phase")
    if Path("/logos/deploy_key").exists():
        raise RuntimeError("verification cannot execute with a deploy key mounted")


def require_scratch_identity() -> None:
    """Refuse to run repository code on an unexpected daemon-side bind."""
    marker = os.environ.get("LOGOS_VERIFICATION_SCRATCH_MARKER")
    authoritative = os.environ.get("LOGOS_SESSION_PHASE") == "verify"
    if not authoritative and marker is None:
        return
    if authoritative and marker is None:
        raise RuntimeError("authoritative verification requires a dedicated disk scratch identity")
    if not authoritative or not marker or not re.fullmatch("[0-9a-f]{64}", marker):
        raise RuntimeError("invalid verification scratch identity")
    try:
        fd = os.open(SCRATCH_ROOT / ".logos-verifier-scratch", os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
        with os.fdopen(fd, "rb") as handle:
            info = os.fstat(fd)
            if stat.S_ISREG(info.st_mode) and info.st_uid == 0 and handle.read(65) == marker.encode("ascii"):
                return
    except OSError:
        pass
    raise RuntimeError("verification scratch bind does not match the reserved disk filesystem")


def _scratch_directory(prefix: str) -> tempfile.TemporaryDirectory[str]:
    # The authoritative verifier never lets tempfile pick a different
    # directory if the dedicated mount is unavailable or too full.
    authoritative = os.environ.get("LOGOS_SESSION_PHASE") == "verify"
    return tempfile.TemporaryDirectory(prefix=prefix, dir=SCRATCH_ROOT if authoritative else None)


def _environment(home: Path) -> dict[str, str]:
    # Do not inherit the agent's HOME, Maven/npm startup options, Git helpers,
    # proxies, or model endpoint. Build scripts get only their own scratch home.
    environment = {
        "PATH": os.environ.get("PATH", "/usr/local/bin:/usr/bin:/bin"),
        "HOME": str(home),
        "MAVEN_OPTS": f"-Duser.home={home}",
        "LANG": "C.UTF-8",
        "LC_ALL": "C.UTF-8",
        "CI": "true",
        "NG_CLI_ANALYTICS": "false",
        "GIT_CONFIG_GLOBAL": "/dev/null",
        "GIT_CONFIG_NOSYSTEM": "1",
        "npm_config_offline": "true",
        "npm_config_audit": "false",
        "npm_config_fund": "false",
    }
    if os.environ.get("LOGOS_SESSION_PHASE") == "verify":
        environment["TMPDIR"] = str(SCRATCH_ROOT)
        # Java does not use TMPDIR for java.io.tmpdir. Include forked JVMs.
        environment["JAVA_TOOL_OPTIONS"] = f"-Djava.io.tmpdir={SCRATCH_ROOT}"
    if os.environ.get("JAVA_HOME"):
        environment["JAVA_HOME"] = os.environ["JAVA_HOME"]
    return environment


def _cgroup_value(name: str, key: str | None = None) -> int | None:
    """One number of the container's own cgroup, or None where it is not readable."""
    try:
        text = (CGROUP / name).read_text()
    except OSError:
        return None
    for line in text.splitlines():
        fields = line.split()
        if key is None and len(fields) == 1 and fields[0].isdigit():
            return int(fields[0])
        if key is not None and len(fields) == 2 and fields[0] == key and fields[1].isdigit():
            return int(fields[1])
    return None


def _limit_events() -> tuple[int, int]:
    """How often the kernel killed for memory and refused a process in this container."""
    return _cgroup_value("memory.events", "oom_kill") or 0, _cgroup_value("pids.events", "max") or 0


def _megabytes(value: int | None) -> str:
    return "unknown" if value is None else f"{value // (1024 * 1024)} MiB"


def _interruption(returncode: int, before: tuple[int, int], seconds: float) -> str | None:
    """Why a failed command counts as stopped by its container, or None for an ordinary failure."""
    killed, refused = (now - earlier for now, earlier in zip(_limit_events(), before))
    # A refused fork fails with EAGAIN; the build tool may then exit with an
    # ordinary status, without a signal or a memory kill.
    if returncode >= 0 and not killed and not refused:
        return None
    if returncode < 0:
        try:
            name = signal.Signals(-returncode).name
        except ValueError:
            name = f"signal {-returncode}"
        stopped = f"stopped by {name} after {seconds:.0f} s"
    else:
        stopped = f"failed with exit status {returncode} after {seconds:.0f} s"
    peak, limit = _cgroup_value("memory.peak"), _cgroup_value("memory.max")
    memory = f"memory peak {_megabytes(peak)} of {_megabytes(limit)}"
    if killed and peak is not None and limit is not None and peak < limit * 0.9:
        # The kernel also counts its host-wide kills here. A container far
        # below its own limit was not the one that ran out of memory.
        cause = f"the kernel killed {killed} process(es) while the host was out of memory ({memory})"
    elif killed:
        cause = f"the kernel killed {killed} process(es) at the container memory limit ({memory})"
    elif refused:
        cause = f"the container process limit of {_cgroup_value('pids.max')} was reached ({memory})"
    else:
        cause = f"the container recorded no memory or process limit event ({memory})"
    return f"{stopped}: {cause}. The check did not finish; this is not a compile or test result"


def _run(command: list[str], directory: Path, environment: dict[str, str]) -> None:
    print(f"[verify] {directory.name}: {' '.join(command)}", flush=True)
    before = _limit_events()
    started = time.monotonic()
    try:
        subprocess.run(command, cwd=directory, env=environment, check=True, timeout=COMMAND_TIMEOUT)
    except subprocess.CalledProcessError as exc:
        reason = _interruption(exc.returncode, before, time.monotonic() - started)
        if reason is None:
            raise
        raise Interrupted(f"{command[0]} {reason}") from exc


def _git(checkout: Path, environment: dict[str, str], *arguments: str) -> str:
    if checkout.is_symlink() or not checkout.is_dir():
        raise RuntimeError("verification checkout must be a directory, not a symlink")
    result = subprocess.run(
        [
            "git",
            "-C",
            str(checkout),
            "-c",
            "core.hooksPath=/dev/null",
            "-c",
            "core.fsmonitor=false",
            "-c",
            "core.attributesFile=/dev/null",
            "-c",
            "core.autocrlf=false",
            "-c",
            "core.splitIndex=false",
            *arguments,
        ],
        env=environment,
        check=True,
        capture_output=True,
        text=True,
        timeout=COMMAND_TIMEOUT,
    )
    return result.stdout.strip()


def _validate_tree(tree: str) -> None:
    if not re.fullmatch(r"[0-9a-f]{40}|[0-9a-f]{64}", tree):
        raise ValueError("LOGOS_VERIFICATION_TREE must be a full Git tree object ID")


def candidate_tree(checkout: Path) -> str:
    """Read the runner's tree, or stage a manual check in a private index."""
    with _scratch_directory("logos-verify-index-") as directory:
        scratch = Path(directory)
        environment = _environment(scratch)
        environment["GIT_INDEX_FILE"] = str(scratch / "index")
        if os.environ.get("LOGOS_SESSION_PHASE") == "verify":
            tree = os.environ.get("LOGOS_VERIFICATION_TREE", "")
            _validate_tree(tree)
        else:
            # The agent's manual check includes unstaged edits and new files,
            # but never changes the real index or an authoritative proof.
            _git(checkout, environment, "read-tree", "HEAD")
            _git(checkout, environment, "add", "--all", "--", ".")
            tree = _git(checkout, environment, "write-tree")
        if _git(checkout, environment, "cat-file", "-t", tree) != "tree":
            raise ValueError("verification requires a Git tree object")
        return tree


def export_candidate(checkout: Path, destination: Path, tree: str, scratch: Path) -> None:
    """Export only candidate blobs, without archive attributes or working files."""
    _validate_tree(tree)
    destination.mkdir()
    environment = _environment(scratch)
    environment["GIT_INDEX_FILE"] = str(scratch / "index")
    _git(checkout, environment, "read-tree", tree)
    _git(checkout, environment, f"--work-tree={destination}", "checkout-index", "--all", f"--prefix={destination}/")
    root = destination.resolve()
    for path in destination.rglob("*"):
        if path.is_symlink() and not path.resolve().is_relative_to(root):
            raise RuntimeError(f"candidate symlink leaves the exported tree: {path.relative_to(destination)}")


def verify_service(service: str, checkout: Path, cache: Path, tree: str) -> None:
    if service not in SERVICES:
        raise ValueError(f"unsupported service: {service}")
    with _scratch_directory("logos-verify-") as directory:
        scratch = Path(directory)
        home = scratch / "home"
        home.mkdir()
        exported = scratch / "repo"
        export_candidate(checkout, exported, tree, scratch)
        working = exported / service
        if working.is_symlink() or not working.is_dir():
            raise RuntimeError(f"cannot verify missing or linked service directory: {service}")
        environment = _environment(home)
        if service == "logos-webservice":
            repository = scratch / "maven-repository"
            shutil.copytree(cache / "maven-repository", repository)
            _run(
                [
                    "mvn",
                    "--offline",
                    "--batch-mode",
                    "--no-transfer-progress",
                    f"-Dmaven.repo.local={repository}",
                    "test-compile",
                ],
                working,
                environment,
            )
        else:
            npm_cache = scratch / "npm-cache"
            shutil.copytree(cache / "npm-cache", npm_cache)
            _run(
                ["npm", "ci", "--offline", "--no-audit", "--no-fund", "--cache", str(npm_cache)],
                working,
                environment,
            )
            angular = ["node", "node_modules/@angular/cli/bin/ng.js"]
            _run([*angular, "build", "--configuration", "production"], working, environment)
            _run([*angular, "test", "--watch=false"], working, environment)


def verify_repository(command: str, checkout: Path, tree: str) -> None:
    """Run a team's build/test command only on an exported candidate without credentials."""
    if not command.strip() or "\0" in command or len(command) > 4000:
        raise ValueError("repository verification requires a build and test command")
    with _scratch_directory("logos-verify-repository-") as directory:
        scratch = Path(directory)
        home = scratch / "home"
        home.mkdir()
        exported = scratch / "repo"
        export_candidate(checkout, exported, tree, scratch)
        environment = _environment(home)
        # Reuse installed offline caches, with private writable copies per check.
        npm_cache = CACHE / "npm-cache"
        if npm_cache.is_dir():
            shutil.copytree(npm_cache, scratch / "npm-cache")
            environment["npm_config_cache"] = str(scratch / "npm-cache")
        maven_cache = CACHE / "maven-repository"
        if maven_cache.is_dir():
            local_maven = home / ".m2" / "repository"
            local_maven.parent.mkdir()
            shutil.copytree(maven_cache, local_maven)
        if WORKSPACE_CACHE.is_dir():
            # The workspace cache of a linked repository, mounted read-only:
            # toolchains and dependencies the agent phase downloaded.
            environment["LOGOS_CACHE_DIR"] = str(WORKSPACE_CACHE)
        _run(["/bin/sh", "-ec", command], exported, environment)


def main(arguments: list[str] | None = None) -> int:
    try:
        require_credential_free()
        require_scratch_identity()
        arguments = sys.argv[1:] if arguments is None else arguments
        if arguments:
            if any(service not in SERVICES for service in arguments):
                raise ValueError(f"explicit services must be one of: {', '.join(SERVICES)}")
            paths = arguments
        else:
            paths = json.loads(os.environ.get("LOGOS_VERIFICATION_PATHS", "null"))
            if not isinstance(paths, list):
                raise ValueError("LOGOS_VERIFICATION_PATHS must be a JSON array from the runner")
        services = selected_services(paths)
        tree = candidate_tree(CHECKOUT)
        mode = os.environ.get("LOGOS_VERIFICATION_MODE", "logos")
        if mode == "repository":
            verify_repository(os.environ.get("LOGOS_VERIFICATION_COMMAND", ""), CHECKOUT, tree)
            print("[verify] PASSED repository build and test command", flush=True)
            return 0
        if mode != "logos":
            raise ValueError("unknown verification mode")
        if not services:
            print("[verify] No changed Java or Angular service; no compile check selected.", flush=True)
        failed = interrupted = False
        for service in services:
            try:
                verify_service(service, CHECKOUT, CACHE, tree)
            except Interrupted as exc:
                print(f"[verify] INTERRUPTED {service}: {exc}", file=sys.stderr, flush=True)
                interrupted = True
            except (OSError, RuntimeError, subprocess.SubprocessError) as exc:
                print(f"[verify] FAILED {service}: {exc}", file=sys.stderr, flush=True)
                failed = True
            else:
                print(f"[verify] PASSED {service}", flush=True)
        # An ordinary failure is a result even if another check was interrupted.
        return 1 if failed else INTERRUPTED if interrupted else 0
    except Interrupted as exc:
        print(f"[verify] INTERRUPTED: {exc}", file=sys.stderr, flush=True)
        return INTERRUPTED
    except (OSError, RuntimeError, ValueError, subprocess.SubprocessError) as exc:
        print(f"[verify] FAILED: {exc}", file=sys.stderr, flush=True)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
