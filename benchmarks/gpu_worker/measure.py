"""Replay a virtual GPU worker's production WebSocket against an offline peer."""

import argparse
import contextlib
import hashlib
import json
import platform
import subprocess
import tempfile
import time
import uuid
from pathlib import Path

HERE = Path(__file__).resolve().parent


def docker(*args):
    return subprocess.check_output(["docker", *map(str, args)], text=True).strip()


@contextlib.contextmanager
def container(name, *args):
    docker("run", "-d", "--name", name, *args)
    try:
        yield
    finally:
        docker("rm", "-f", name)


def measure(image, candidate, output, worker_cpus, fixture_cpus, calibration=False, coverage_dir=None):
    name = "logos-gpu-replay-" + uuid.uuid4().hex[:12]
    fixture = str(HERE) + ":/bench:ro"
    with tempfile.TemporaryDirectory() as output_dir:
        out = Path(output_dir) / "worker.json"
        with container(
            name,
            "--network",
            "none",
            "--cpuset-cpus",
            fixture_cpus,
            "--cpus",
            "2",
            "--memory",
            "384m",
            "-v",
            fixture,
            "-v",
            output_dir + ":/out",
            "--entrypoint",
            "uvicorn",
            image,
            "--app-dir",
            "/bench",
            "calibration_peer:app" if calibration else "peer:app",
            "--host",
            "127.0.0.1",
            "--port",
            "32002",
            "--no-access-log",
        ):
            command = (
                [image]
                if candidate is None
                else [
                    "-v",
                    str(candidate.resolve()) + ":/bench-worker:ro",
                    "--entrypoint",
                    "python3",
                    image,
                    "/bench/native_fixture.py",
                ]
            )
            if candidate is not None:
                warmup = HERE.parents[1] / "logos-workernode/logos_worker_node/flashinfer_warmup.py"
                command = ["-v", str(warmup.resolve()) + ":/app/logos_worker_node/flashinfer_warmup.py:ro", *command]
            if calibration and candidate is not None:
                probe = HERE.parents[1] / "logos-workernode/logos_worker_node/vllm_probe.py"
                command = ["-v", str(probe.resolve()) + ":/app/logos_worker_node/vllm_probe.py:ro", *command]
            if coverage_dir is not None:
                coverage_dir.mkdir(parents=True, exist_ok=True)
                command = ["-e", "GOCOVERDIR=/coverage", "-v", str(coverage_dir.resolve()) + ":/coverage", *command]
            with container(
                name + "-worker",
                "--network",
                "container:" + name,
                "--cpuset-cpus",
                worker_cpus,
                "--cpus",
                "2",
                "--memory",
                "1g",
                "-v",
                fixture,
                "-e",
                "LOGOS_API_KEY=benchmark-worker-key",
                "-e",
                "LOGOS_URL=http://127.0.0.1:32002",
                "-e",
                "LOGOS_ALLOW_INSECURE_HTTP=true",
                "-e",
                "HF_HUB_OFFLINE=1",
                "-e",
                "LOGOS_SIM_NODE_NAME=benchmark-worker",
                *command,
            ):
                deadline = time.monotonic() + (425 if calibration else 180)
                while time.monotonic() < deadline and not out.exists():
                    if docker("inspect", "-f", "{{.State.Running}}", name + "-worker") != "true":
                        break
                    time.sleep(0.5)
                result = json.loads(out.read_text()) if out.exists() else {"error": "worker did not complete"}
                if "error" in result:
                    for cn in (name, name + "-worker"):
                        print(docker("logs", cn)[-2500:])
                    raise RuntimeError(result["error"])
                # Read PID 1 after the identical workload. The pinned control peer remains
                # outside the worker's PID namespace and cgroup.
                proc = docker("exec", name + "-worker", "python3", "/bench/resources.py")
                result.update(json.loads(proc))
                if candidate is not None:
                    result["binary_sha256"] = hashlib.sha256(candidate.read_bytes()).hexdigest()
                result.update(
                    image_id=docker("image", "inspect", "-f", "{{.Id}}", image),
                    platform=platform.machine(),
                    worker_cpus=worker_cpus,
                    fixture_cpus=fixture_cpus,
                )
                if coverage_dir is not None:
                    expected = "/usr/local/bin/logos-worker" if candidate is None else "/bench-worker"
                    if result["executable_pid1"] != expected:
                        raise ValueError(f"expected native worker as PID 1, got {result['executable_pid1']}")
                    # Go writes coverage counters on a normal return from main.
                    docker("stop", "--time", "30", name + "-worker")
                output.write_text(json.dumps(result) + "\n")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", required=True)
    parser.add_argument("--candidate", type=Path)
    parser.add_argument("--calibration", action="store_true")
    parser.add_argument("--coverage-dir", type=Path)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--worker-cpus", default="4,5")
    parser.add_argument("--fixture-cpus", default="2,3")
    args = parser.parse_args()
    measure(
        args.image,
        args.candidate,
        args.output,
        args.worker_cpus,
        args.fixture_cpus,
        args.calibration,
        args.coverage_dir,
    )
