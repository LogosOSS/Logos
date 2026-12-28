"""Start the published worker stage with its default command and a simulated engine installation."""

import argparse
import json
import os
import subprocess
import tempfile
import time
import uuid
from pathlib import Path

from measure import HERE, container, docker


def check_worker_port(name, filename, port):
    compose = HERE.parents[1] / "logos-workernode" / filename
    model = json.loads(
        subprocess.check_output(
            ["docker", "compose", "-f", compose, "config", "--no-env-resolution", "--format", "json"],
            env={**os.environ, "WORKER_PORT": str(port)},
        )
    )
    service = model["services"]["logos-workernode"]
    mode, *command = service["healthcheck"]["test"]
    if mode != "CMD":
        raise ValueError(f"{filename} must invoke the worker TCP check directly")
    health_port = service["environment"].get("WORKER_PORT")
    if health_port != str(port) or not any(
        p["target"] == port and int(p["published"]) == port for p in service["ports"]
    ):
        raise ValueError(f"{filename} must use the configured worker port for publishing and health checks")
    docker("exec", "-e", f"WORKER_PORT={health_port}", name, *(arg.replace("$$", "$") for arg in command))


def smoke(image):
    if json.loads(docker("image", "inspect", "-f", "{{json .Config.Cmd}}", image)) != ["/usr/local/bin/logos-worker"]:
        raise ValueError(f"{image} does not start the native worker by default")
    # Check the image before mounting the simulated engine and test fixtures.
    docker(
        "run",
        "--rm",
        "--network",
        "none",
        "--entrypoint",
        "python3",
        image,
        "-c",
        "from importlib.util import find_spec; "
        "from logos_worker_node import vllm_probe, vllm_launch, flashinfer_warmup; "
        "assert not any(find_spec('logos_worker_node.' + name) for name in ('main', 'lane_manager', 'logos_bridge'))",
    )
    with tempfile.TemporaryDirectory() as temp:
        port = 8080
        config = Path(temp, "config.yml")
        config.write_text(f"worker:\n  port: {port}\nlogos:\n  enabled: false\n")
        name = "logos-gpu-release-" + uuid.uuid4().hex[:12]
        with container(
            name,
            "--network",
            "none",
            "--cap-drop",
            "ALL",
            "--security-opt",
            "no-new-privileges",
            "--read-only",
            "--tmpfs",
            "/tmp",
            "--tmpfs",
            "/app/data",
            "-v",
            str(config) + ":/app/config.yml:ro",
            "-v",
            str(HERE) + ":/bench:ro",
            image,
        ):
            deadline = time.monotonic() + 30
            while True:
                try:
                    output = subprocess.check_output(
                        ["docker", "exec", name, "python3", "/bench/resources.py", str(port)],
                        stderr=subprocess.STDOUT,
                        text=True,
                    )
                    result = json.loads(output)
                    break
                except subprocess.CalledProcessError as error:
                    if time.monotonic() >= deadline:
                        raise RuntimeError(error.output) from error
                    time.sleep(0.25)
            if result["executable_pid1"] != "/usr/local/bin/logos-worker":
                raise ValueError(result)
            for filename in ("docker-compose.yml", "docker-compose.dev.yml"):
                check_worker_port(name, filename, port)
            docker("stop", "--time", "10", name)
            if docker("inspect", "-f", "{{.State.ExitCode}}", name) != "0":
                raise ValueError("the worker did not shut down cleanly")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", required=True)
    smoke(parser.parse_args().image)
