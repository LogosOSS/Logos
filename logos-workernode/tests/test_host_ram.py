"""Tests for the worker-side host-RAM measurement helpers."""

from __future__ import annotations

import os
import sys
from unittest.mock import MagicMock, patch

import pytest

from logos_worker_node import calibration, host_ram


@pytest.mark.skipif(
    sys.platform != "linux",
    reason="/proc/<pid>/smaps_rollup and /proc/<pid>/status are Linux-only",
)
def test_read_process_rss_returns_positive_for_self():
    """The current Python process has a non-zero RSS via /proc/self/status."""
    pid = os.getpid()
    mb = host_ram.read_process_rss_mb(pid)
    assert mb > 0


@pytest.mark.skipif(
    sys.platform != "linux",
    reason="/proc is Linux-only",
)
def test_walk_process_tree_includes_root_pid():
    pid = os.getpid()
    tree = host_ram.walk_process_tree(pid)
    assert pid in tree


def test_read_process_pss_returns_zero_for_missing_pid():
    # PID 0 never has a /proc entry; PSS read must fail-soft to 0.0
    assert host_ram.read_process_pss_mb(0) == 0.0


def test_read_process_rss_returns_zero_for_missing_pid():
    assert host_ram.read_process_rss_mb(0) == 0.0


def test_walk_process_tree_handles_dead_pid():
    """A non-existent pid yields an empty tree (not a crash)."""
    assert host_ram.walk_process_tree(2**30) == set()


def test_measure_process_tree_falls_back_to_rss_when_pss_unavailable():
    """If smaps_rollup is empty/unreadable, fall back to RSS-summing the tree."""
    fake_pid = 12345
    with (
        patch.object(host_ram, "walk_process_tree", return_value={fake_pid, 12346}),
        patch.object(host_ram, "read_process_pss_mb", return_value=0.0),
        patch.object(host_ram, "read_process_rss_mb", side_effect=[500.0, 250.0]),
    ):
        mb, source = host_ram.measure_process_tree_host_ram_mb(fake_pid)
    assert source == "rss"
    assert mb == pytest.approx(750.0)


def test_measure_process_tree_prefers_pss_when_available():
    """When PSS readings exist, they are preferred over RSS to avoid TP double-count."""
    fake_pid = 12345
    with (
        patch.object(host_ram, "walk_process_tree", return_value={fake_pid, 12346}),
        patch.object(host_ram, "read_process_pss_mb", side_effect=[600.0, 300.0]),
        patch.object(host_ram, "read_process_rss_mb", side_effect=[5000.0, 4900.0]),
    ):
        mb, source = host_ram.measure_process_tree_host_ram_mb(fake_pid)
    assert source == "pss"
    assert mb == pytest.approx(900.0)


def test_measure_process_tree_unknown_for_dead_root():
    mb, source = host_ram.measure_process_tree_host_ram_mb(2**30)
    assert mb == 0.0
    assert source == "unknown"


@pytest.mark.parametrize("pss, expected", [(300.0, 600.0), (0.0, 1000.0)])
def test_awake_calibration_counts_the_probe_and_its_workers(pss, expected):
    with (
        patch.object(host_ram, "walk_process_tree", return_value={12345, 12346}),
        patch.object(host_ram, "read_process_pss_mb", return_value=pss),
        patch.object(host_ram, "read_process_rss_mb", return_value=500.0),
    ):
        assert calibration._sample_awake_host_ram_mb(12345) == expected


def test_awake_calibration_does_not_report_a_missing_probe_as_free():
    assert calibration._sample_awake_host_ram_mb(2**30) is None


def test_host_ram_pressure_after_caching_defers_probe_without_blacklisting_or_retrying_tp(tmp_path):
    floor = MagicMock(return_value=True)
    cache = MagicMock(enabled=True, _cache_hub=tmp_path / "hub")
    cache.ensure_cached_sync.return_value = str(tmp_path)

    def available_mb():
        return 8192.0 if cache.ensure_cached_sync.called else 16384.0

    with (
        patch.object(calibration, "_kill_stale_vllm_workers"),
        patch.object(calibration, "query_gpu_vram", return_value={0: {"total_mb": 24000.0}}),
        patch.object(calibration, "sample_vram_mb", return_value=500.0),
        patch.object(calibration, "_sample_host_ram_available_mb", side_effect=available_mb) as samples,
        patch.object(calibration, "spawn_vllm") as spawn,
        patch.object(calibration, "_record_failed_command") as blacklist,
    ):
        result = calibration.calibrate_with_tp_escalation(
            {"model": "org/model"},
            host_ram_for_tp=lambda tp: {1: 4096.0, 2: 12288.0}[tp],
            establish_host_ram_floor=floor,
            vllm_binary="vllm",
            port=11499,
            log_dir=tmp_path,
            sleep_level=0,
            ready_timeout_s=60.0,
            available_gpus=2,
            model_cache=cache,
        )

    assert not result.success and result.retryable_fatal_reason == "host-ram-pressure"
    floor.assert_called_once_with(12288.0)
    assert "12288 MiB" in result.error and "8192 MiB" in result.error
    assert result.unsupported_reason is None and not result.capacity_oom
    spawn.assert_not_called()
    blacklist.assert_not_called()
    samples.assert_called_once()
    cache.release_cache_use.assert_called_once_with("org/model")


def test_remote_code_verdict_stops_tp_search_with_host_ram_budget(tmp_path):
    def reject(plan, **kwargs):
        assert plan["_host_ram_mb"] == 12288.0
        assert "--trust-remote-code" not in plan.get("extra_args", [])
        return calibration.CalibrationResult(
            model=plan["model"],
            tensor_parallel_size=plan["tensor_parallel_size"],
            gpu_devices="",
            kv_cache_sent_mb=0.0,
            success=False,
            unsupported_reason="requires-trust-remote-code",
        )

    with patch.object(calibration, "calibrate_model", side_effect=reject) as probe:
        result = calibration.calibrate_with_tp_escalation(
            {"model": "org/model"},
            host_ram_for_tp=lambda tp: {1: 4096.0, 2: 12288.0}[tp],
            vllm_binary="vllm",
            port=11499,
            log_dir=tmp_path,
            sleep_level=0,
            ready_timeout_s=60.0,
            available_gpus=2,
        )

    assert result.unsupported_reason == "requires-trust-remote-code"
    probe.assert_called_once()
