"""Generate manual limits contracts from the original Python worker telemetry projection."""

import argparse
import json
from pathlib import Path

from logos.benchmarks.worker_limits import worker_limits

MODEL = "Qwen/Qwen3.8-27B"


def fixtures():
    def gpu(index, memory, capability):
        return {
            "name": "GPU" + str(index),
            "kind": "nvidia",
            "memory_total_mb": memory,
            "extra": {"index": index, "compute_capability": capability},
        }

    config = {
        "vllm": True,
        "gpu_devices": "0",
        "vllm_config": {
            "dtype": "float16",
            "kv_cache_memory_bytes": "1G",
            "extra_args": ["--pipeline-parallel-size=2", "--hf-overrides", '{"safe":1,"api_key":"fixture"}'],
            "enable_prefix_caching": True,
        },
    }
    lane = {
        "lane_id": "warm",
        "model": MODEL,
        "runtime_state": "loaded",
        "lane_config": config,
        "is_static": True,
        "nightly_vllm_version": "v0.32.0",
        "nightly_prefix_caching_checked": True,
        "launch_settings": {"kv_cache_dtype": "fp8_e4m3", "speculative_config": ""},
        "backend_metrics": {"pipeline_parallel_size": 1},
    }
    devices = [gpu(0, 24576, "8.9"), gpu(1, 12000, "7.0")]
    runtimes = [
        {},
        {"devices": {"nvidia_smi_available": True, "devices": devices}, "lanes": [lane]},
        {
            "devices": {"nvidia_smi_available": True, "devices": devices},
            "lanes": [{**lane, "is_static": False}],
            "gpu_devices": "1",
        },
        {
            "devices": {
                "mode": "metal",
                "telemetry_available": True,
                "devices": [{"kind": "metal", "memory_total_mb": 8192}],
            }
        },
        {
            "devices": {"nvidia_smi_available": True, "devices": devices},
            "lanes": [{**lane, "nightly_blocked_vllm_fields": ["enable_prefix_caching"]}],
            "gpu_devices": "none",
        },
    ]
    return [
        {"runtime": runtime, "model": MODEL, "expected": worker_limits({"runtime": runtime}, MODEL)}
        for runtime in runtimes
    ]


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--out", type=Path, required=True)
    args = p.parse_args()
    args.out.write_text(json.dumps(fixtures(), indent=2) + "\n")
