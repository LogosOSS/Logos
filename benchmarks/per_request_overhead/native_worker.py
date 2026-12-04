"""Start the release Go worker with simulated NVIDIA telemetry and the benchmark HTTP engine."""

import json
import os
from pathlib import Path


def native_command(image: str, binary: str, name: str, python: str, benchmark: Path) -> list[str]:
    if not image:
        return [python, str(benchmark / "native_worker.py")]
    if not binary:
        raise ValueError("LOGOS_BENCH_WORKER_BIN must name the release binary")
    command = [
        "docker",
        "run",
        "--rm",
        "--name",
        name,
        "--network",
        "host",
        "-v",
        f"{Path(binary).resolve()}:/bench-worker:ro",
        "-v",
        f"{benchmark}:/benchmarks/per_request_overhead:ro",
        "-e",
        "LOGOS_BENCH_WORKER_BIN=/bench-worker",
        "-e",
        "HF_HUB_OFFLINE=1",
    ]
    for key in (
        "LOGOS_BENCH_MODEL",
        "LOGOS_BENCH_LANE_PORT",
        "LOGOS_BENCH_SHARED_KEY",
        "LOGOS_BENCH_ORCHESTRATOR_URL",
        "LOGOS_BENCH_IS_SLEEPING_DELAY_MS",
        "LOGOS_LANE_STATUS_TTL_S",
        "LOGOS_WORKER_PERF_TRACE",
    ):
        command.extend(["-e", key])
    return command + ["--entrypoint", "python3", image, "/benchmarks/per_request_overhead/native_worker.py"]


def main():
    from harness.gpusim import state
    from harness.nodesim.entrypoint import build_scenario

    model = os.environ["LOGOS_BENCH_MODEL"]
    port = int(os.environ["LOGOS_BENCH_LANE_PORT"])
    state_path = Path(os.environ[state.STATE_ENV_VAR])
    state_path.parent.mkdir(parents=True, exist_ok=True)
    state.save(build_scenario().to_state(), state_path)
    config = {
        "worker": {
            "name": "bench-worker",
            "host": "127.0.0.1",
            "port": 18081,
            "gpu_devices": "0",
            "lane_port_start": port,
            "lane_port_end": port,
            "max_lanes": 1,
            "auto_reboot_on_stuck_gpu": False,
            "prefetch_missing_models": False,
            "cache_path": "/tmp/worker-cache",
            "models_path": "/tmp/worker-models",
        },
        "logos": {
            "enabled": True,
            "logos_url": os.environ["LOGOS_BENCH_ORCHESTRATOR_URL"],
            "shared_key": os.environ["LOGOS_BENCH_SHARED_KEY"],
            "allow_insecure_http": True,
            "capabilities_models": [model],
        },
        "static_lanes": [
            {
                "model": model,
                "gpu_devices": "0",
                "vllm_config": {
                    "kv_cache_memory_bytes": "1G",
                    "enable_sleep_mode": True,
                    "vllm_binary": "/benchmarks/per_request_overhead/mock_vllm.py",
                },
            }
        ],
    }
    cfg = Path(os.environ["LOGOS_WORKER_NODE_CONFIG"])
    cfg.parent.mkdir(parents=True, exist_ok=True)
    cfg.write_text(json.dumps(config))
    binary = os.environ.get("LOGOS_BENCH_WORKER_BIN", "/usr/local/bin/logos-worker")
    os.execv(binary, [binary])


if __name__ == "__main__":
    main()
