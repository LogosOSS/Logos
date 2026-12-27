from __future__ import annotations

import builtins
import json
import os
import sys
from pathlib import Path
from unittest.mock import Mock

import pytest

from logos_worker_node import flashinfer_cache as cache
from logos_worker_node import flashinfer_warmup as helper


@pytest.fixture
def identity(monkeypatch, tmp_path):
    monkeypatch.setattr(cache.sys, "platform", "linux")
    environment = {"nvidia-smi": "GPU-test, Example adapter, 7.5, 600.0", "nvcc": "release 13.0"}
    monkeypatch.setattr(cache, "_output", lambda name, *args: environment[name])
    monkeypatch.setattr(cache.metadata, "version", lambda name: "1.0")
    torch_build = tmp_path / "torch-version.py"
    torch_build.write_text("git_version = 'build1'\n")
    dist = Mock()
    dist.locate_file.return_value = torch_build
    monkeypatch.setattr(cache.metadata, "distribution", lambda name: dist)
    monkeypatch.setattr(cache, "_RUNTIME_PINS", tmp_path / "FLASHINFER_RUNTIME_SHA256")
    cache._RUNTIME_PINS.write_text("1" * 64)
    monkeypatch.delenv("FLASHINFER_WORKSPACE_BASE", raising=False)
    return environment


def test_fingerprint_tracks_warmup_inputs(identity, tmp_path, monkeypatch):
    shapes = [(32, 8, 128), (40, 8, 128)]
    path = cache.receipt_path(tmp_path, shapes)
    assert path is not None
    assert path == cache.receipt_path(tmp_path, list(reversed(shapes)))
    assert path != cache.receipt_path(tmp_path, shapes[:1])
    with monkeypatch.context() as change:
        change.setattr(cache.metadata, "version", lambda name: "2.0" if name == "torch" else "1.0")
        assert path != cache.receipt_path(tmp_path, shapes)
    with monkeypatch.context() as change:
        change.setenv("CUDA_VISIBLE_DEVICES", "1")
        assert path != cache.receipt_path(tmp_path, shapes)
    for key in identity:
        original = identity[key]
        identity[key] = original.replace("7.5", "8.0") if key == "nvidia-smi" else "release 13.1"
        assert path != cache.receipt_path(tmp_path, shapes)
        identity[key] = original


def test_missing_image_fingerprint_runs_warmup(identity, tmp_path):
    cache._RUNTIME_PINS.unlink()
    assert cache.receipt_path(tmp_path, []) is None


def test_worker_build_commit_keeps_receipt_but_runtime_changes_invalidate_it(identity, tmp_path, monkeypatch):
    commit = tmp_path / "BUILD_COMMIT"
    monkeypatch.setattr(cache, "Path", lambda path: commit if path == "/app/BUILD_COMMIT" else Path(path))
    pins = tmp_path / "FLASHINFER_RUNTIME_SHA256"
    pins.write_text("1" * 64)
    commit.write_text("a" * 40)
    first = cache.receipt_path(tmp_path, [])
    assert first is not None
    commit.write_text("b" * 40)
    assert cache.receipt_path(tmp_path, []) == first
    pins.write_text("2" * 64)
    assert cache.receipt_path(tmp_path, []) != first
    pins.write_text("1" * 64)
    (tmp_path / "torch-version.py").write_text("git_version = 'different-build-of-same-version'\n")
    assert cache.receipt_path(tmp_path, []) != first
    pins.write_text("invalid")
    assert cache.receipt_path(tmp_path, []) is None


@pytest.mark.parametrize("variable", ["CC", "CXX", "NVCC_APPEND_FLAGS", "NVCC_PREPEND_FLAGS", "LD_LIBRARY_PATH"])
def test_compiler_inputs_invalidate_receipt(identity, tmp_path, monkeypatch, variable):
    before = cache.receipt_path(tmp_path, [])
    monkeypatch.setenv(variable, "changed-input")
    assert before is not None and cache.receipt_path(tmp_path, []) != before


def test_replacement_between_reading_maps_and_hashing_does_not_issue_receipt(tmp_path, monkeypatch):
    kernel = tmp_path / "kernel.so"
    kernel.write_bytes(b"first")
    loaded = kernel.stat()
    replacement = tmp_path / "other.so"
    replacement.write_bytes(b"other")

    def loaded_then_replaced(_):
        replacement.replace(kernel)
        return {kernel.name: (loaded.st_dev, loaded.st_ino)}

    monkeypatch.setattr(cache, "_loaded_kernels", loaded_then_replaced)
    receipt = tmp_path / "receipt.json"
    cache.record_kernels(receipt)
    assert not receipt.exists()


@pytest.mark.parametrize("gpu", ["", "incomplete, row", "GPU-test, Example adapter, [N/A], 600.0"])
def test_unknown_gpu_runs_warmup(identity, tmp_path, gpu):
    identity["nvidia-smi"] = gpu
    assert cache.receipt_path(tmp_path, []) is None


def test_missing_version_or_tool_runs_warmup(identity, tmp_path, monkeypatch):
    monkeypatch.setattr(cache.metadata, "version", Mock(side_effect=cache.metadata.PackageNotFoundError))
    assert cache.receipt_path(tmp_path, []) is None
    monkeypatch.setattr(cache, "_output", Mock(side_effect=FileNotFoundError))
    assert cache.receipt_path(tmp_path, []) is None


def test_records_only_loaded_kernels_and_detects_changes(tmp_path, monkeypatch):
    root = tmp_path / "flashinfer"
    root.mkdir()
    kernel = root / "kernel.so"
    kernel.write_bytes(b"first")
    unrelated = root / "other.so"
    unrelated.write_bytes(b"other")
    receipt = root / "receipt.json"
    st = kernel.stat()
    dev = f"{os.major(st.st_dev):x}:{os.minor(st.st_dev):x}"
    maps = f"0000-0001 r-xp 0 {dev} {st.st_ino} {kernel}\n0001-0002 r-xp 0 00:01 2 /elsewhere/lib.so\nshort line\n"
    read_text = Path.read_text
    monkeypatch.setattr(Path, "read_text", lambda self: maps if str(self) == "/proc/self/maps" else read_text(self))
    cache.record_kernels(receipt)
    assert cache.cache_hit(receipt)
    unrelated.unlink()
    assert cache.cache_hit(receipt)
    kernel.write_bytes(b"other")  # Equal size still requires a miss.
    assert not cache.cache_hit(receipt)
    kernel.unlink()
    assert not cache.cache_hit(receipt)
    receipt.write_text("{")
    assert not cache.cache_hit(receipt)
    receipt.write_text("[]")
    assert not cache.cache_hit(receipt)
    receipt.write_text(json.dumps({"artifacts": {}, "checksum": cache._checksum(receipt, {})}))
    assert not cache.cache_hit(receipt)
    receipt.unlink()
    maps = ""
    cache.record_kernels(receipt)
    assert not receipt.exists()
    maps = f"0000-0001 r-xp 0 00:01 1 {kernel} (deleted)\n"
    cache.record_kernels(receipt)
    assert not receipt.exists()


@pytest.mark.parametrize("name", ["../external.so", "/etc/passwd", "symlink.so", "empty.so"])
def test_malformed_artifact_reference_is_a_miss(tmp_path, name):
    root = tmp_path / "flashinfer"
    root.mkdir()
    external = tmp_path / "external.so"
    external.write_bytes(b"test")
    (root / "symlink.so").symlink_to(external)
    (root / "empty.so").touch()
    artifacts = {name: cache._digest(external)}
    receipt = root / "receipt.json"
    receipt.write_text(json.dumps({"artifacts": artifacts, "checksum": cache._checksum(receipt, artifacts)}))
    assert not cache.cache_hit(receipt)


@pytest.mark.parametrize("partial", [None, "single", "batch"])
def test_successful_warmup_skips_torch_on_next_boot(identity, tmp_path, monkeypatch, caplog, partial):
    caplog.set_level("INFO")
    # The explicit per-cache override also determines where the receipt and artifacts live.
    monkeypatch.setenv("FLASHINFER_WORKSPACE_BASE", str(tmp_path))
    root = tmp_path / ".cache" / "flashinfer"
    root.mkdir(parents=True)
    (root / "kernel.so").write_bytes(b"kernel")
    st = (root / "kernel.so").stat()
    monkeypatch.setattr(cache, "_loaded_kernels", lambda _: {"kernel.so": (st.st_dev, st.st_ino)})
    torch = Mock()
    torch.cuda.get_device_capability.return_value = (7, 5)
    flash = Mock()
    if partial == "single":
        flash.single_prefill_with_kv_cache.side_effect = ValueError("unsupported")
    monkeypatch.setitem(sys.modules, "torch", torch)
    monkeypatch.setitem(sys.modules, "flashinfer", flash)
    monkeypatch.setattr(helper, "_warm_batch_prefill", lambda *args: partial != "batch")
    assert helper.warmup(str(tmp_path / "ignored"))
    if partial:
        assert list(root.glob(".logos-warmup-*.json")) == []
        return
    original_import = builtins.__import__

    def without_cuda(name, *args, **kwargs):
        if name in {"torch", "flashinfer"}:
            pytest.fail(f"cache hit tried to import {name}")
        return original_import(name, *args, **kwargs)

    monkeypatch.setattr(builtins, "__import__", without_cuda)
    assert helper.warmup(str(tmp_path / "ignored"))
    assert "FlashInfer warmup cache hit" in caplog.text
