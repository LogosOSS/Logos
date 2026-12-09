"""Import the deployment's engine resource contract for workstation measurements."""

import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "logos-workernode/deploy/snapshot"))

from logos_snapshot_cluster import RUN_LABEL, SNAPSHOTS, Cluster, SnapshotError  # noqa: E402
from logos_snapshot_resources import (  # noqa: E402
    ENGINE_CONTAINER,
    ENGINE_PORT,
    RESTORE_POD,
    SNAPSHOT_NAME,
    SOURCE_POD,
    EngineConfig,
    pod_snapshot,
    restore_pod,
    source_pod,
)

PilotConfig = EngineConfig

__all__ = [
    "ENGINE_CONTAINER",
    "ENGINE_PORT",
    "RESTORE_POD",
    "RUN_LABEL",
    "SNAPSHOT_NAME",
    "SNAPSHOTS",
    "SOURCE_POD",
    "Cluster",
    "PilotConfig",
    "SnapshotError",
    "pod_snapshot",
    "restore_pod",
    "source_pod",
]
