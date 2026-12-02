"""Durable local ownership of a single Snapshot serving pod."""

import fcntl
import json
import os
import re
import stat
from contextlib import contextmanager
from pathlib import Path

from logos_snapshot_cluster import RUN_LABEL, SnapshotError

SCOPE_ANNOTATION = "logos.ai/serving-configuration"


def _matches(expected, actual, field=""):
    """Match the requested values after Kubernetes added default fields and tolerations."""
    if isinstance(expected, dict):
        return isinstance(actual, dict) and all(k in actual and _matches(v, actual[k], k) for k, v in expected.items())
    if isinstance(expected, list):
        if not isinstance(actual, list):
            return False
        if field == "tolerations":
            return all(any(_matches(item, observed) for observed in actual) for item in expected)
        return len(expected) == len(actual) and all(_matches(want, got) for want, got in zip(expected, actual))
    return actual == expected


def _state_root():
    configured = os.environ.get("LOGOS_SNAPSHOT_STATE_DIR")
    root = Path(configured) if configured else Path.home() / ".local" / "state" / "logos-snapshot"
    if not root.is_absolute() or ".." in root.parts:
        raise ValueError("LOGOS_SNAPSHOT_STATE_DIR must be an absolute directory")
    return root


def state_name(value):
    """CLI records are single JSON filenames inside the separately configured state directory."""
    path = Path(value)
    if path.parent != Path(".") and path.parent != _state_root():
        raise ValueError("use a filename inside LOGOS_SNAPSHOT_STATE_DIR")
    match = re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9._-]{0,119}\.json", path.name, re.ASCII)
    if match is None:
        raise ValueError("use a non-hidden .json filename of up to 125 ASCII characters")
    return match.group(0)


@contextmanager
def _state_directory():
    root = _state_root()
    root.mkdir(mode=0o700, parents=True, exist_ok=True)
    directory = os.open(root, os.O_DIRECTORY | os.O_RDONLY | os.O_NOFOLLOW)
    try:
        info = os.fstat(directory)
        if info.st_uid != os.geteuid() or stat.S_IMODE(info.st_mode) & 0o077:
            raise SnapshotError("LOGOS_SNAPSHOT_STATE_DIR must be owned by the operator and private (0700)")
        yield directory
    finally:
        os.close(directory)


@contextmanager
def _open_file(directory, name, flags, mode, *, published=False):
    fd = os.open(name, flags | os.O_NOFOLLOW | os.O_NONBLOCK, 0o600, dir_fd=directory)
    try:
        info = os.fstat(fd)
        if not stat.S_ISREG(info.st_mode) or info.st_uid != os.geteuid():
            raise SnapshotError("expected an operator-owned regular state file")
        if info.st_nlink != 1:
            # A crash directly after publishing may leave both private names for the receipt.
            temporary = None
            if published and info.st_nlink == 2:
                try:
                    temporary = os.stat(".pending-" + name, dir_fd=directory, follow_symlinks=False)
                except FileNotFoundError:
                    pass
            if temporary is None or not os.path.samestat(info, temporary):
                raise SnapshotError("state file links leave the private record")
        with os.fdopen(fd, mode, encoding="utf-8", closefd=False) as file:
            yield file
    finally:
        os.close(fd)


@contextmanager
def _exclusive_operation(directory, name):
    with _open_file(directory, name + ".lock", os.O_CREAT | os.O_RDWR, "r+") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as exc:
            raise SnapshotError(f"another operation is using {name}") from exc
        yield


@contextmanager
def _atomic_write(directory, name, *, replace):
    # The per-record lock owns this name. A terminated writer may have left an incomplete file.
    temporary = ".pending-" + name
    try:
        os.unlink(temporary, dir_fd=directory)
    except FileNotFoundError:
        pass
    with _open_file(directory, temporary, os.O_WRONLY | os.O_CREAT | os.O_EXCL, "w") as output:
        try:
            yield output
            output.flush()
            os.fsync(output.fileno())
            if replace:
                os.replace(temporary, name, src_dir_fd=directory, dst_dir_fd=directory)
            else:
                os.link(temporary, name, src_dir_fd=directory, dst_dir_fd=directory, follow_symlinks=False)
        finally:
            try:
                os.unlink(temporary, dir_fd=directory)
            except FileNotFoundError:
                pass  # Successful replace consumed the temporary name.
        os.fsync(directory)


def read_receipt(path):
    name = state_name(path)
    with _state_directory() as directory, _open_file(directory, name, os.O_RDONLY, "r", published=True) as file:
        return json.load(file)


@contextmanager
def new_receipt(path):
    """Publish the complete capture receipt exactly once."""
    name = state_name(path)
    with _state_directory() as directory, _exclusive_operation(directory, name):
        try:
            os.stat(name, dir_fd=directory, follow_symlinks=False)
        except FileNotFoundError:
            pass
        else:
            raise FileExistsError(f"receipt already exists: {name}")
        with _atomic_write(directory, name, replace=False) as output:
            yield output


class DeploymentJournal:
    def __init__(self, directory, name, scope):
        self.directory = directory
        self.name = name
        self.scope = scope
        try:
            with _open_file(directory, name, os.O_RDONLY, "r") as file:
                self.state = json.load(file)
        except FileNotFoundError:
            self.state = {}
        if self.state and self.state.get("scope") != scope:
            raise SnapshotError("ownership record belongs to a different deployment; inspect before replacing it")

    @classmethod
    @contextmanager
    def open(cls, path, scope):
        name = state_name(path)
        with _state_directory() as directory, _exclusive_operation(directory, name):
            yield cls(directory, name, scope)

    def write(self, phase, run, mode, uid=None):
        value = {"scope": self.scope, "run": run, "mode": mode, "phase": phase, "uid": uid}
        with _atomic_write(self.directory, self.name, replace=True) as output:
            json.dump(value, output)
        self.state = value

    def identify(self, pod, manifest):
        meta = pod["metadata"]
        state = self.state
        if (
            not state
            or not meta.get("uid")
            or meta.get("labels", {}).get(RUN_LABEL) != state.get("run")
            or (state.get("uid") is not None and meta["uid"] != state["uid"])
        ):
            raise SnapshotError("existing pod has no matching local ownership record")
        if state.get("phase") in {"creating", "verifying", "activating"} and (
            meta.get("annotations", {}).get(SCOPE_ANNOTATION) != self.scope
            or not _matches(manifest["metadata"].get("annotations", {}), meta.get("annotations", {}))
            or not _matches(manifest["spec"], pod.get("spec"))
        ):
            raise SnapshotError("pending pod differs from its immutable serving configuration")
        return meta["uid"]
