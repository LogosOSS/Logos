"""Measure one vLLM model at one GPU placement requested by the Go worker."""

from __future__ import annotations

import json
import logging
import os
import signal
import sys
import threading
from pathlib import Path

from logos_worker_node.calibration import _CALIBRATION_PORT, _READY_TIMEOUT_S, _try_calibrate, result_to_profile_dict


def main() -> None:
    plan, level, p2p, directory = json.load(sys.stdin)
    cancelled = threading.Event()
    active = None

    def stop(signum, frame):
        cancelled.set()
        # Initial KV trials start vLLM before the final measurement registers
        # its process. They also lead their own process group. Only signal
        # groups whose leader is still a direct child of this one-shot probe.
        children = Path(f"/proc/self/task/{os.getpid()}/children")
        try:
            child_pids = {int(pid) for pid in children.read_text().split()}
        except OSError:
            child_pids = set()
        if active is not None and active.poll() is None:
            child_pids.add(active.pid)
        for pid in child_pids:
            try:
                if os.getpgid(pid) == pid:
                    os.killpg(pid, signal.SIGTERM)
            except ProcessLookupError:
                pass

    def register(proc):
        nonlocal active
        active = proc
        if cancelled.is_set():
            stop(None, None)

    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    logging.basicConfig(stream=sys.stderr, level=logging.WARNING)
    result = _try_calibrate(
        plan,
        vllm_binary="vllm",
        port=_CALIBRATION_PORT,
        log_dir=Path(directory),
        sleep_level=level,
        ready_timeout_s=_READY_TIMEOUT_S,
        nccl_p2p_available=p2p,
        cancel_event=cancelled,
        proc_callback=register,
    )
    fields = (
        "success",
        "error",
        "unsupported_reason",
        "retryable_fatal_reason",
        "node_unhealthy_reason",
        "observed_reason",
        "capacity_oom",
        "stages",
        "probe_command",
        "tensor_parallel_size",
        "gpu_devices",
        "kv_cache_sent_mb",
        "base_residency_mb",
        "loaded_vram_mb",
        "host_ram_mb",
        "sleeping_residual_mb",
        "min_kv_cache_mb",
        "max_kv_cache_mb",
        "max_model_len",
        "cold_load_time_s",
        "wake_from_sleep_time_s",
        "metal_capacity_floor_mb",
    )
    json.dump(
        {"result": {k: getattr(result, k) for k in fields}, "profile": result_to_profile_dict(result)}, sys.stdout
    )


if __name__ == "__main__":
    main()
