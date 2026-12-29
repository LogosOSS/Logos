"""Calibration of hybrid Mamba/SSM models: --max-num-seqs is estimated from the ceilings that vLLM named.

These tests live apart from test_calibration.py, which the CI job does not run (it spawns real vLLM processes).
"""

from pathlib import Path
from unittest.mock import MagicMock, patch

import pytest

from logos_worker_node.calibration import _estimate_max_num_seqs, _parse_kv_to_mb, calibrate_model


@pytest.fixture(autouse=True)
def _pin_backend_to_cuda(monkeypatch):
    monkeypatch.setenv("LOGOS_WORKER_BACKEND", "cuda")


@pytest.fixture(autouse=True)
def probe_host_ram():
    """Keep simulated probe PIDs out of the host's real process tree."""
    with patch("logos_worker_node.calibration.measure_process_tree_host_ram_mb", return_value=(0.0, "unknown")) as read:
        yield read


def _make_search_plan(model: str = "org/test-model", **overrides) -> dict:
    """A plan without kv_cache_memory_bytes, so that the KV search runs."""
    return {"model": model, **overrides}


def _patch_search_infra(*, wait_ready_side_effect, gpu_vram_total_mb: float = 8000.0):
    """The external dependencies of a KV search: processes, GPU readings and the sleep probe."""
    proc = MagicMock()
    proc.pid = 12345
    proc.poll.return_value = None
    total = gpu_vram_total_mb
    snapshot = {0: {"total_mb": total, "used_mb": 500.0, "free_mb": total - 500.0}}
    return {
        "spawn": patch("logos_worker_node.calibration.spawn_vllm", return_value=(proc, ["vllm", "serve"])),
        "stop": patch("logos_worker_node.calibration.stop_vllm"),
        "ready": patch("logos_worker_node.calibration.wait_ready", side_effect=wait_ready_side_effect),
        "gpu_vram": patch("logos_worker_node.calibration.query_gpu_vram", return_value=snapshot),
        "sample": patch("logos_worker_node.calibration.sample_vram_mb", side_effect=[500.0, 7500.0, 600.0, 600.0]),
        "sleep": patch("logos_worker_node.calibration.time.sleep"),
        "wait_sleep": patch("logos_worker_node.calibration.wait_sleep_state"),
        "post": patch("logos_worker_node.calibration._post", return_value=(200, {})),
        "kill_stale": patch("logos_worker_node.calibration._kill_stale_vllm_workers"),
        "load_failed": patch("logos_worker_node.calibration._load_failed_commands", return_value=set()),
        "load_succeeded": patch("logos_worker_node.calibration._load_succeeded_commands", return_value=set()),
        "record_succeeded": patch("logos_worker_node.calibration._record_succeeded_command"),
        "remove_failed": patch("logos_worker_node.calibration._remove_failed_command"),
    }


def _run_search_calibrate(patches, plan=None, tmp_path: Path | None = None):
    plan = plan or _make_search_plan()
    managers = {k: p.__enter__() for k, p in patches.items()}
    try:
        result = calibrate_model(
            plan,
            vllm_binary="vllm",
            port=11499,
            log_dir=tmp_path or Path("/tmp/test-calibration-logs"),
            sleep_level=1,
            ready_timeout_s=60.0,
        )
    finally:
        for p in patches.values():
            p.__exit__(None, None, None)
    return result, managers


def test_max_num_seqs_estimate_follows_the_ceilings_vllm_named_per_kv_size():
    # Ceilings that vLLM named for a hybrid Mamba model: about 42 per GiB of KV cache.
    named = {1024.0: 42, 4096.0: 169, 5120.0: 212, 6144.0: 254}

    assert _estimate_max_num_seqs({}, 4096.0, 1024) is None
    # The lowest ceiling per MB sets the rate, with a margin below it.
    assert _estimate_max_num_seqs({1024.0: 42}, 4096.0, 1024) == 151
    assert _estimate_max_num_seqs({1024.0: 42}, 6144.0, 1024) == 226
    assert _estimate_max_num_seqs(named, 6144.0, 1024) == 226
    # A tighter ceiling at a larger size lowers the rate for every size after it.
    assert _estimate_max_num_seqs({1024.0: 42, 4096.0: 120}, 5120.0, 1024) == 135
    # No estimate when it reaches the limit that applies anyway, or leaves no room for one sequence.
    assert _estimate_max_num_seqs({1024.0: 42}, 30720.0, 1024) is None
    assert _estimate_max_num_seqs({1024.0: 42}, 4096.0, 100) is None
    assert _estimate_max_num_seqs({1024.0: 1}, 1024.0, 1024) is None


class _MambaServer:
    """A vLLM that rejects --max-num-seqs above a ceiling that depends on the KV cache size.

    ``ceiling_gib`` maps the KV size in GiB to the ceiling vLLM names. Every start is recorded with the KV size and the
    ``max_num_seqs`` it carried, and every rejection with the reason.
    """

    def __init__(self, ceiling_gib):
        self.ceiling_gib = ceiling_gib
        self.starts: list[tuple[float, int | None]] = []
        self.rejected: list[tuple[float, int | None]] = []

    def ceiling(self, kv_mb: float) -> int:
        return int(self.ceiling_gib(kv_mb / 1024.0))

    def spawn(self, plan, vllm_binary, host, port, log_path, kv_cache_memory_bytes, **kwargs):
        self.starts.append((_parse_kv_to_mb(kv_cache_memory_bytes), plan.get("max_num_seqs")))
        proc = MagicMock()
        proc.pid = 12345
        proc.poll.return_value = None
        return (proc, ["vllm", "serve"])

    def ready(self, *args, **kwargs):
        kv, seqs = self.starts[-1]
        if (seqs or 1024) > self.ceiling(kv):
            self.rejected.append((kv, seqs))
            raise RuntimeError("vLLM exited (code=1)")

    def suggestion(self, log_tail):
        return self.ceiling(self.starts[-1][0])

    def patches(self):
        patches = _patch_search_infra(wait_ready_side_effect=self.ready, gpu_vram_total_mb=8000.0)
        patches["spawn"] = patch("logos_worker_node.calibration.spawn_vllm", side_effect=self.spawn)
        patches["ready"] = patch("logos_worker_node.calibration.wait_ready", side_effect=self.ready)
        patches["maxseq"] = patch("logos_worker_node.calibration._extract_vllm_max_seq_len", return_value=8192)
        patches["suggest"] = patch(
            "logos_worker_node.calibration._extract_vllm_max_model_len_suggestion", return_value=None
        )
        patches["seqs"] = patch(
            "logos_worker_node.calibration._extract_vllm_max_num_seqs_suggestion", side_effect=self.suggestion
        )
        return patches


def test_a_hybrid_mamba_calibration_is_rejected_for_max_num_seqs_only_at_the_first_probe():
    """The ceiling grows with the KV cache, so the first rejection predicts the others: no later probe and no final
    start begins with vLLM's default of 1024 sequences."""
    server = _MambaServer(lambda gib: 42.3 * gib)

    result, _ = _run_search_calibrate(server.patches(), plan=_make_search_plan())

    assert result.success, result.error
    assert server.rejected == [(1024.0, None)]
    assert len(server.starts) > 3
    # Every start after the rejection carries a value below the ceiling of its own size.
    assert all(seqs is not None and seqs <= server.ceiling(kv) for kv, seqs in server.starts[2:]), server.starts
    # The lane reuses what vLLM named at the smallest size, never an estimate.
    assert result.max_num_seqs == 42


def test_an_estimate_above_the_ceiling_is_rejected_once_and_the_retry_names_the_real_ceiling():
    # Proportional up to 3 GiB, then with a lower rate: the estimate from the first probe is too high at 4 GiB.
    server = _MambaServer(lambda gib: 42.3 * gib if gib <= 3 else 0.85 * 42.3 * gib)

    result, _ = _run_search_calibrate(server.patches(), plan=_make_search_plan())

    assert result.success, result.error
    first, too_high = server.rejected[0], server.rejected[1]
    assert first == (1024.0, None)
    assert too_high[0] > 3072.0 and too_high[1] is not None and too_high[1] > server.ceiling(too_high[0])
    # The ceiling vLLM named at that size tightens every later estimate: no further rejection.
    assert len(server.rejected) == 2, server.rejected
    assert result.max_num_seqs == 42


def test_the_lane_gets_a_working_max_num_seqs_even_if_only_an_estimated_probe_succeeded():
    """The smallest size can name the ceiling and still fail for another reason (too little KV cache). The first
    probe that comes up then ran with an estimate, and the lane must not start with vLLM's default of 1024 either."""
    server = _MambaServer(lambda gib: 42.3 * gib)
    start_ready = server.ready

    def ready(*args, **kwargs):
        if server.starts[-1][0] < 2048.0:
            server.rejected.append(server.starts[-1])
            raise RuntimeError("vLLM exited (code=1)")
        return start_ready(*args, **kwargs)

    patches = server.patches()
    patches["ready"] = patch("logos_worker_node.calibration.wait_ready", side_effect=ready)

    result, _ = _run_search_calibrate(patches, plan=_make_search_plan())

    assert result.success, result.error
    assert 0 < result.max_num_seqs <= server.ceiling(2048.0)


def test_the_saved_cap_works_at_the_smallest_usable_size_even_if_a_larger_probe_names_a_higher_ceiling():
    """1 GiB names a ceiling and still fails, 2 GiB succeeds with an estimate, and a larger size rejects its
    estimate and names a higher ceiling. The lane may use the smallest size, so the cap is the lowest value that
    worked."""
    server = _MambaServer(lambda gib: 42.3 * gib if gib <= 2 else 0.85 * 42.3 * gib)
    start_ready = server.ready

    def ready(*args, **kwargs):
        if server.starts[-1][0] < 2048.0:
            server.rejected.append(server.starts[-1])
            raise RuntimeError("vLLM exited (code=1)")
        return start_ready(*args, **kwargs)

    patches = server.patches()
    patches["ready"] = patch("logos_worker_node.calibration.wait_ready", side_effect=ready)

    result, _ = _run_search_calibrate(patches, plan=_make_search_plan())

    assert result.success, result.error
    assert result.min_kv_cache_mb == 2048.0
    # A larger probe did name a ceiling above the estimate that worked at 2 GiB.
    assert any(kv > 2048.0 and seqs is not None and seqs > 84 for kv, seqs in server.starts), server.starts
    assert 0 < result.max_num_seqs <= server.ceiling(2048.0)


def test_a_plan_that_pins_max_num_seqs_is_not_estimated():
    server = _MambaServer(lambda gib: 42.3 * gib)

    _run_search_calibrate(server.patches(), plan=_make_search_plan(max_num_seqs=30))

    assert server.rejected == []
    assert {seqs for _, seqs in server.starts} == {30}
