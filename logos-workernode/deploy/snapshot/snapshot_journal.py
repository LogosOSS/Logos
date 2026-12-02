"""Durable local ownership of a single Snapshot serving pod."""

import fcntl
import json
import os
import tempfile
from contextlib import contextmanager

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


@contextmanager
def _exclusive_operation(path):
    with path.with_name(path.name + ".lock").open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as exc:
            raise SnapshotError(f"another operation is using {path.name}") from exc
        yield


def _sync_directory(path):
    directory = os.open(path, os.O_RDONLY)
    try:
        os.fsync(directory)
    finally:
        os.close(directory)


@contextmanager
def new_receipt(path):
    """Expose the receipt only after the capture and complete write have succeeded."""
    with _exclusive_operation(path):
        if path.exists():
            raise FileExistsError(f"receipt already exists: {path}")
        with tempfile.NamedTemporaryFile(mode="w", dir=path.parent, encoding="utf-8") as output:
            yield output
            output.flush()
            os.fsync(output.fileno())
            os.link(output.name, path)
            _sync_directory(path.parent)


class DeploymentJournal:
    def __init__(self, path, scope):
        self.path = path
        self.scope = scope
        self.state = json.loads(path.read_text()) if path.exists() else {}
        if self.state and self.state.get("scope") != scope:
            raise SnapshotError("ownership record belongs to a different deployment; inspect before replacing it")

    @classmethod
    @contextmanager
    def open(cls, path, scope):
        with _exclusive_operation(path):
            yield cls(path, scope)

    def write(self, phase, run, mode, uid=None):
        value = {"scope": self.scope, "run": run, "mode": mode, "phase": phase, "uid": uid}
        with tempfile.NamedTemporaryFile(mode="w", dir=self.path.parent, delete=False) as output:
            json.dump(value, output)
            output.flush()
            os.fsync(output.fileno())
        os.replace(output.name, self.path)
        _sync_directory(self.path.parent)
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
