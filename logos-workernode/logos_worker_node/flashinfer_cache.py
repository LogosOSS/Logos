"""Validate FlashInfer kernel reuse without importing the CUDA runtime."""

from __future__ import annotations

import csv
import hashlib
import json
import logging
import os
import re
import stat
import subprocess
import sys
import tempfile
from importlib import metadata
from pathlib import Path

logger = logging.getLogger(__name__)


def _output(*args: str) -> str:
    return subprocess.check_output(args, stderr=subprocess.DEVNULL, text=True, timeout=5).strip()


def _digest(path: Path) -> str:
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


_RUNTIME_PINS = Path("/app/FLASHINFER_RUNTIME_SHA256")


def _runtime_identity() -> dict:
    versions = {
        name: metadata.version(name) for name in ("torch", "flashinfer-python", "vllm", "apache-tvm-ffi", "triton")
    }
    torch_build = metadata.distribution("torch").locate_file("torch/version.py")
    if not _RUNTIME_PINS.is_file():
        raise ValueError("Missing image runtime fingerprint")
    pins = _RUNTIME_PINS.read_text().strip()
    if not re.fullmatch(r"[0-9a-f]{64}", pins):
        raise ValueError("Invalid image runtime fingerprint")
    return {"versions": versions, "torch_build": _digest(Path(torch_build)), "locked_gpu_pins": pins}


def receipt_path(root: Path, shapes: list[tuple[int, int, int]]) -> Path | None:
    """Use cheap system and package metadata before loading Torch or opening a CUDA context."""
    if sys.platform != "linux":
        return None
    try:
        gpus = list(
            csv.reader(
                _output(
                    "nvidia-smi", "--query-gpu=uuid,name,compute_cap,driver_version", "--format=csv,noheader,nounits"
                ).splitlines(),
                skipinitialspace=True,
            )
        )
        if not gpus or any(
            len(row) != 4
            or not row[0].startswith("GPU-")
            or not row[1]
            or not re.fullmatch(r"\d+\.\d+", row[2])
            or not re.fullmatch(r"\d+(?:\.\d+)+", row[3])
            for row in gpus
        ):
            return None
        compiler = _output("nvcc", "--version")
        if not compiler:
            return None
        key = {
            "format": 2,
            "warmup": _digest(Path(__file__).with_name("flashinfer_warmup.py")),
            "python": sys.implementation.cache_tag,
            "gpus": gpus,
            "software": _runtime_identity(),
            "nvcc": compiler,
            "environment": {
                k: v
                for k, v in os.environ.items()
                if k.startswith(("FLASHINFER_", "CUDA_", "NVIDIA_", "TORCH_CUDA_"))
                or k in {"NVCC_APPEND_FLAGS", "NVCC_PREPEND_FLAGS", "CC", "CXX", "LD_LIBRARY_PATH"}
            },
            "shapes": sorted(shapes),
        }
        fingerprint = hashlib.sha256(json.dumps(key, sort_keys=True).encode()).hexdigest()
        return root.resolve() / f".logos-warmup-{fingerprint}.json"
    except (OSError, ValueError, csv.Error, subprocess.SubprocessError, metadata.PackageNotFoundError) as exc:
        logger.debug("FlashInfer warmup identity unavailable: %s", exc)
        return None


def _artifact_digest(root: Path, name: str, expected: tuple[int, int] | None = None) -> str:
    path = root / name
    if Path(name).is_absolute() or path.suffix != ".so" or path.resolve() != path:
        raise ValueError("Invalid FlashInfer kernel artifact")
    with open(path, "rb", opener=lambda p, flags: os.open(p, flags | os.O_NOFOLLOW | os.O_NONBLOCK)) as stream:
        st = os.fstat(stream.fileno())
        identity = (st.st_dev, st.st_ino)
        if not stat.S_ISREG(st.st_mode) or st.st_size == 0 or (expected is not None and identity != expected):
            raise ValueError("Invalid or replaced FlashInfer kernel artifact")
        digest = hashlib.file_digest(stream, "sha256").hexdigest()
        end = path.stat()
        if (st.st_dev, st.st_ino, st.st_size, st.st_ctime_ns) != (end.st_dev, end.st_ino, end.st_size, end.st_ctime_ns):
            raise ValueError("FlashInfer kernel changed during verification")
        return digest


def _checksum(receipt: Path, artifacts: dict[str, str]) -> str:
    return hashlib.sha256(json.dumps([receipt.name, artifacts], sort_keys=True).encode()).hexdigest()


def cache_hit(receipt: Path) -> bool:
    try:
        if receipt.is_symlink() or not receipt.is_file() or receipt.stat().st_size > 1024 * 1024:
            return False
        data = json.loads(receipt.read_text())
        artifacts = data["artifacts"]
        return (
            isinstance(artifacts, dict)
            and bool(artifacts)
            and data["checksum"] == _checksum(receipt, artifacts)
            and all(_artifact_digest(receipt.parent, name) == digest for name, digest in artifacts.items())
        )
    except (OSError, UnicodeError, TypeError, KeyError, ValueError, RuntimeError):
        return False


def _loaded_kernels(root: Path) -> dict[str, tuple[int, int]]:
    """Only attest the shared objects the successful warmup actually loaded on Linux."""
    kernels = {}
    for line in Path("/proc/self/maps").read_text().splitlines():
        row = line.split(maxsplit=5)
        if len(row) == 6 and row[5].startswith(f"{root}/"):
            path = Path(row[5])
            if row[5].endswith(".so (deleted)"):
                raise ValueError("Loaded FlashInfer kernel was removed")
            if path.suffix == ".so":
                major, minor = row[3].split(":")
                identity = (os.makedev(int(major, 16), int(minor, 16)), int(row[4]))
                name = str(path.relative_to(root))
                if kernels.setdefault(name, identity) != identity:
                    raise ValueError("Loaded FlashInfer kernel was replaced")
    return kernels


def record_kernels(receipt: Path) -> None:
    root = receipt.parent
    try:
        artifacts = {name: _artifact_digest(root, name, identity) for name, identity in _loaded_kernels(root).items()}
        if not artifacts:
            return
        with tempfile.NamedTemporaryFile(mode="w", dir=root, delete=False) as tmp:
            try:
                json.dump({"artifacts": artifacts, "checksum": _checksum(receipt, artifacts)}, tmp)
                tmp.flush()
                os.replace(tmp.name, receipt)
            finally:
                Path(tmp.name).unlink(missing_ok=True)
    except (OSError, UnicodeError, ValueError, RuntimeError) as exc:
        logger.debug("Could not record FlashInfer warmup: %s", exc)
