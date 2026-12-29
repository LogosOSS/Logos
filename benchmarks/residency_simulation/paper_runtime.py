"""Adapter for the frozen replication package. No application server or worker imports."""

from __future__ import annotations

import hashlib
import importlib
import os
import sys
import tempfile
from contextlib import contextmanager
from pathlib import Path
from types import ModuleType, SimpleNamespace
from unittest.mock import patch

# Only these reviewed modules from the historical artifact may be loaded.
# The package initializers also start application imports and are deliberately absent.
_MODULES = """
background_refresh benchmarks.reservations residency_policy terminal_logging timeouts
queue.models sdi.models pipeline.ettft_estimator pipeline.latency_store
capacity.demand_tracker capacity.host_ram_ledger capacity.lane_comparator
capacity.lane_restore capacity.vram_ledger capacity.capacity_planner
""".split()
RUNTIME_SHA256 = "9aa6da0543b915fa4f7194c8493188df4cd56fdbd176d3d38004deda193b0dbe"


def source_files(root: Path) -> dict[Path, bytes]:
    base = root / "runtime-source/orchestrator/app/src/anontool"
    files = {}
    for module in _MODULES:
        path = Path(*module.split(".")).with_suffix(".py")
        files[path] = (base / path).read_bytes()
    return files


def fingerprint(files: dict[Path, bytes]) -> str:
    digest = hashlib.sha256()
    for path, data in files.items():
        digest.update(path.as_posix().encode() + b"\0" + hashlib.sha256(data).digest())
    return digest.hexdigest()


class _Metrics:
    def __getattr__(self, _name):
        return self

    def labels(self, **_labels):
        return self

    def inc(self, *_):
        pass

    observe = set = inc


@contextmanager
def historical_runtime(root: Path):
    """Import an isolated, checksum-verified subset for one serial experiment."""
    files = source_files(root)
    if fingerprint(files) != RUNTIME_SHA256:
        raise ValueError("Unexpected paper runtime sources. Check the replication package version.")
    if any(key == "anontool" or key.startswith("anontool.") for key in sys.modules):
        raise RuntimeError("Run the paper benchmark in a fresh interpreter.")
    # Load exactly the verified bytes, never add the artifact to sys.path.
    with tempfile.TemporaryDirectory() as directory:
        for path, source in files.items():
            dest = Path(directory) / path
            dest.parent.mkdir(parents=True, exist_ok=True)
            dest.write_bytes(source)
        package = ModuleType("anontool")
        package.__path__ = [directory]
        sys.modules["anontool"] = package
        sys.modules["anontool.monitoring"] = SimpleNamespace(prometheus_metrics=_Metrics())
        sys.modules["anontool.anontoolnode_registry"] = SimpleNamespace(
            AnonToolNodeCommandError=RuntimeError, AnonToolNodeRuntimeRegistry=object
        )
        sys.modules["anontool.sdi.anontoolnode_facade"] = SimpleNamespace(AnonToolNodeSchedulingDataFacade=object)
        try:
            # An unrelated local environment must not change the frozen policy.
            env = {k: v for k, v in os.environ.items() if not k.startswith(("ANONTOOL_", "ANONTOOLNODE_"))}
            with patch.dict(os.environ, env, clear=True):
                yield SimpleNamespace(
                    planner=importlib.import_module("anontool.capacity.capacity_planner"),
                    demand=importlib.import_module("anontool.capacity.demand_tracker"),
                    estimator=importlib.import_module("anontool.pipeline.ettft_estimator"),
                    models=importlib.import_module("anontool.sdi.models"),
                )
        finally:
            for key in list(sys.modules):
                if key == "anontool" or key.startswith("anontool."):
                    del sys.modules[key]
