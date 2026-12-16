"""Deployment records on disk.

One JSON file per deployment under ``<state dir>/deployments``. The command line creates the file. From then on only
the daemon writes it. Every write replaces the file atomically, so a reader sees the old or the new record and never a
half-written one.

The record is also the memory of the manager: after a restart it continues from the recorded phase.
"""

from __future__ import annotations

import contextlib
import json
import logging
import os
import re
import shutil
import time
import uuid
from dataclasses import dataclass, field
from datetime import datetime, timezone
from enum import Enum
from pathlib import Path

from logos_node_manager.errors import StateError

logger = logging.getLogger(__name__)

# A deployment id becomes a file name, so it is restricted to characters that are safe there.
_ID = re.compile(r"[A-Za-z0-9][A-Za-z0-9._-]{0,63}")
# The Docker tag grammar, with its length limit.
_TAG = re.compile(r"[A-Za-z0-9_][A-Za-z0-9._-]{0,127}")

MAX_EVENTS = 60
KEEP_FINISHED = 30

# The local name ``<image>:previous`` keeps the image of the version that ran before. A deployment cannot ask for this
# tag: the manager moves the name to the running image before it swaps, so the requested release would be lost.
PREVIOUS_TAG = "previous"
# The local name ``<image>:prefetched`` keeps an image that was downloaded before its deployment was ordered. A
# deployment cannot ask for this tag either: it takes the name away after its pull, and the requested release with it.
PREFETCHED_TAG = "prefetched"


class Phase(str, Enum):
    QUEUED = "queued"
    PULLING = "pulling"
    # The node is cordoned at the orchestrator and the running requests finish. With the drain switched off, or without
    # an orchestrator to ask, a deployment passes through this phase at once.
    DRAINING = "draining"
    SWAPPING = "swapping"
    VERIFYING = "verifying"
    ROLLING_BACK = "rolling_back"
    DONE = "done"


class Outcome(str, Enum):
    SUCCEEDED = "succeeded"
    # Compose had nothing to recreate: the container already ran the requested image.
    UNCHANGED = "unchanged"
    ROLLED_BACK = "rolled_back"
    FAILED = "failed"


class FailureKind(str, Enum):
    PULL_FAILED = "pull_failed"
    # The node did not drain within the limit. The cordon was lifted and the running container was not touched.
    DRAIN_TIMEOUT = "drain_timeout"
    # The node never got its turn: another node stayed in maintenance, or this one calibrated, for the whole limit.
    DRAIN_BLOCKED = "drain_blocked"
    # The orchestrator stopped answering after it had cordoned the node, so nobody knows whether the requests are done.
    # The cordon was given back as far as possible and the running container was not touched.
    DRAIN_UNKNOWN = "drain_unknown"
    SWAP_FAILED = "swap_failed"
    VERIFY_FAILED = "verify_failed"
    ROLLBACK_FAILED = "rollback_failed"
    INTERNAL_ERROR = "internal_error"


def utc_now() -> str:
    return datetime.now(timezone.utc).isoformat(timespec="microseconds")


def validate_id(value: str) -> str:
    if not _ID.fullmatch(value):
        raise ValueError(f"invalid deployment id {value!r}: use 1 to 64 letters, digits, '.', '_' or '-'")
    return value


def validate_tag(value: str) -> str:
    if not _TAG.fullmatch(value):
        raise ValueError(f"invalid image tag {value!r}")
    if value == PREVIOUS_TAG:
        raise ValueError(f"the image tag {value!r} is reserved for the previous version")
    if value == PREFETCHED_TAG:
        raise ValueError(f"the image tag {value!r} is reserved for an image that was downloaded early")
    return value


@dataclass
class Deployment:
    """One request to replace the worker container, and everything the manager learned while it ran."""

    id: str
    tag: str
    requested_at: str
    requested_by: str = ""
    phase: Phase = Phase.QUEUED
    outcome: Outcome | None = None
    failure: FailureKind | None = None
    message: str = ""
    started_at: str | None = None
    finished_at: str | None = None
    # Unexpected errors of the manager itself since the phase began. After a few, the deployer gives up on the phase.
    attempts: int = 0

    # The container and image that ran before the deployment. None on a host without a worker container.
    previous_container_id: str | None = None
    previous_running: bool | None = None
    previous_image_id: str | None = None
    previous_image_ref: str | None = None
    # The image that the "previous" name pointed to until this deployment moved it to the image above. It is removed
    # when the deployment has ended.
    stale_image_id: str | None = None

    target_image_ref: str | None = None
    target_image_id: str | None = None
    new_container_id: str | None = None

    # The drain. The times are saved so that a restart of the manager keeps the limits it counts against.
    # When the manager began to ask the orchestrator for the cordon.
    drain_requested_at: str | None = None
    # When the orchestrator granted the cordon, and when it said the node had drained.
    cordoned_at: str | None = None
    drained_at: str | None = None
    # When the cordon was given back. Set on every ending of a deployment that held it.
    cordon_released_at: str | None = None
    # The session of the worker at the orchestrator before the container was replaced. The new container shows up as
    # another session.
    session_before: str | None = None
    # Models that no other node could serve while this node was cordoned: their requests waited for this node.
    sole_replica_models: list[str] = field(default_factory=list)
    # The requests the node still had when the cordon was granted. No new ones arrive after that, so these are the
    # requests the drain waited for.
    drained_requests: int | None = None
    # When the ending was reported and taken: by the orchestrator for a deployment from the command line, by Logos for
    # an order from Logos. None until then.
    reported_at: str | None = None

    # The end of the failed container's log, taken before the rollback removes that container.
    failure_logs: str = ""
    events: list[dict[str, str]] = field(default_factory=list)

    # Core host only: the containers of the compose project when the deployment began. The check tells the containers
    # that the deployment started from the ones that were there already.
    previous_container_ids: list[str] = field(default_factory=list)
    # Core host only: whether the images of those containers are kept under the rollback tag, and the tag most of them
    # ran under (empty when a rollback started them). Without the kept images the core cannot roll back.
    rollback_images_kept: bool = False
    previous_tag: str = ""
    # Core host only, the rolling replacement (see ``rolling``). Whether the deployment does one is settled before
    # anything changes, with the services it replaces that way: those that changed.
    rolling: bool | None = None
    rolling_services: list[str] = field(default_factory=list)
    # When the new version passed its checks. From then on there is no rollback: what is left is ending the old copies.
    verified_at: str | None = None
    # When the deployment began to wait for the copies it takes out to finish their requests.
    retiring_since: str | None = None

    # An order from Logos. Its progress and its ending are reported to Logos, which notifies the admins itself. A
    # deployment from the command line is reported to the orchestrator.
    from_logos: bool = False

    # The compose file of the deployment. Empty means the compose file of the host. Otherwise it is the file that the
    # manager took out of the image of the tag. The deployment uses it from the pull to the end, also after a restart of
    # the manager and when the tag has moved on in the meantime.
    compose_file: str = ""
    compose_sha256: str = ""
    # Whether it is settled which compose file the deployment uses, so that a step that is repeated does not ask again.
    compose_settled: bool = False
    # The registry and both immutable digests selected together before replacing an agent-worker project.
    agent_image_env: dict[str, str] = field(default_factory=dict)
    # The compose file that ran before, which the rollback needs. Empty means the compose file of the host.
    previous_compose_file: str = ""

    @property
    def finished(self) -> bool:
        return self.phase is Phase.DONE

    def to_dict(self) -> dict:
        data = {name: getattr(self, name) for name in self.__dataclass_fields__}
        data["phase"] = self.phase.value
        data["outcome"] = self.outcome.value if self.outcome else None
        data["failure"] = self.failure.value if self.failure else None
        return data

    @classmethod
    def from_dict(cls, data: dict) -> "Deployment":
        known = {name: data[name] for name in cls.__dataclass_fields__ if name in data}
        try:
            known["phase"] = Phase(known.get("phase", Phase.QUEUED.value))
            known["outcome"] = Outcome(known["outcome"]) if known.get("outcome") else None
            known["failure"] = FailureKind(known["failure"]) if known.get("failure") else None
            return cls(**known)
        except (ValueError, TypeError) as exc:
            raise StateError(f"invalid deployment record: {exc}") from exc


def write_atomically(path: Path, payload: str) -> None:
    tmp = path.with_name(f".{path.name}.{os.getpid()}.{uuid.uuid4().hex[:8]}.tmp")
    try:
        with open(tmp, "w", encoding="utf-8") as handle:
            handle.write(payload)
            handle.flush()
            os.fsync(handle.fileno())
        os.replace(tmp, path)
    finally:
        with contextlib.suppress(FileNotFoundError):
            tmp.unlink()


def create_exclusively(path: Path, payload: str) -> bool:
    """Create ``path`` with ``payload`` unless it exists. True if this call created it.

    The content is written to a temporary file first and linked into place, so a reader never sees a partial file. A
    file system without hard links gets the plain exclusive create instead, where a reader may see a partial file for
    a moment. The reader treats that as "not ready yet".
    """
    tmp = path.with_name(f".{path.name}.{os.getpid()}.{uuid.uuid4().hex[:8]}.tmp")
    try:
        with open(tmp, "w", encoding="utf-8") as handle:
            handle.write(payload)
            handle.flush()
            os.fsync(handle.fileno())
        try:
            os.link(tmp, path)
        except FileExistsError:
            return False
        except OSError:
            try:
                fd = os.open(path, os.O_CREAT | os.O_EXCL | os.O_WRONLY)
            except FileExistsError:
                return False
            with os.fdopen(fd, "w", encoding="utf-8") as handle:
                handle.write(payload)
            return True
        return True
    finally:
        with contextlib.suppress(FileNotFoundError):
            tmp.unlink()


class StateStore:
    """The deployment records and the heartbeat file of one manager."""

    def __init__(self, state_dir: Path) -> None:
        self.state_dir = state_dir
        self.deployments_dir = state_dir / "deployments"
        self.heartbeat_file = state_dir / "heartbeat"
        # The compose files that were taken out of images: one directory for each deployment, and ``.current`` for the
        # one that ran last. The name of the latter starts with a dot, so no deployment id can be the same.
        self.compose_dir = state_dir / "compose"
        # Names of files that were skipped, so that the daemon reports each one once and not on every pass.
        self._ignored: set[str] = set()

    def ensure(self) -> None:
        self.deployments_dir.mkdir(parents=True, exist_ok=True)

    def _path(self, deployment_id: str) -> Path:
        return self.deployments_dir / f"{validate_id(deployment_id)}.json"

    @staticmethod
    def _dump(deployment: Deployment) -> str:
        return json.dumps(deployment.to_dict(), indent=2, sort_keys=True) + "\n"

    def submit(self, deployment: Deployment) -> Deployment:
        """Queue a deployment. A second request with the same id returns the first one, so a retry attaches to it."""
        self.ensure()
        validate_tag(deployment.tag)
        if create_exclusively(self._path(deployment.id), self._dump(deployment)):
            return deployment
        existing = self.load(deployment.id)
        if existing is None:
            # The file exists but is not readable yet: another submit is writing it.
            time.sleep(0.2)
            existing = self.load(deployment.id)
        if existing is None:
            raise StateError(f"deployment {deployment.id} exists but cannot be read")
        if existing.tag != deployment.tag:
            raise StateError(f"deployment id {deployment.id} is already used for tag {existing.tag}")
        return existing

    def load(self, deployment_id: str) -> Deployment | None:
        """The record, or None if there is none or it is not readable yet."""
        path = self._path(deployment_id)
        try:
            return Deployment.from_dict(json.loads(path.read_text(encoding="utf-8")))
        except FileNotFoundError:
            return None
        except (OSError, ValueError, StateError) as exc:
            logger.warning("Deployment record %s is not readable: %s", path.name, exc)
            return None

    def save(self, deployment: Deployment) -> None:
        self.ensure()
        write_atomically(self._path(deployment.id), self._dump(deployment))

    def mark_reported(self, deployment_id: str) -> None:
        """Note that Logos took the report of the end. Reads the record again and changes nothing else.

        This runs on the thread that reports, while the deployer may save other records. A finished record is not
        written by the deployer any more, so the one field is safe to set here.
        """
        record = self.load(deployment_id)
        if record is None or not record.finished or record.reported_at is not None:
            return
        record.reported_at = utc_now()
        self.save(record)

    def all(self) -> list[Deployment]:
        """Every readable record, oldest request first. A file whose name is not a deployment id is not a record."""
        if not self.deployments_dir.is_dir():
            return []
        records = []
        for path in self.deployments_dir.glob("*.json"):
            if not _ID.fullmatch(path.stem):
                if path.name not in self._ignored:
                    self._ignored.add(path.name)
                    logger.warning("Ignoring %s: its name is not a deployment id", path)
                continue
            record = self.load(path.stem)
            if record is not None:
                records.append(record)
        return sorted(records, key=lambda record: (record.requested_at, record.id))

    def next_unfinished(self) -> Deployment | None:
        return next((record for record in self.all() if not record.finished), None)

    def latest(self) -> Deployment | None:
        records = self.all()
        return records[-1] if records else None

    def prune(self, keep: int = KEEP_FINISHED) -> None:
        """Delete the oldest finished records beyond ``keep``, and the compose files that belong to them."""
        finished = [record for record in self.all() if record.finished]
        for record in finished[: max(0, len(finished) - keep)]:
            with contextlib.suppress(FileNotFoundError):
                self._path(record.id).unlink()
            shutil.rmtree(self.compose_dir / record.id, ignore_errors=True)

    # ------------------------------------------------------------------ Heartbeat

    def touch_heartbeat(self) -> None:
        self.state_dir.mkdir(parents=True, exist_ok=True)
        write_atomically(self.heartbeat_file, utc_now() + "\n")

    def heartbeat_age(self) -> float | None:
        """Seconds since the daemon last signalled that it is alive, or None if it never did."""
        try:
            return max(0.0, time.time() - self.heartbeat_file.stat().st_mtime)
        except FileNotFoundError:
            return None
