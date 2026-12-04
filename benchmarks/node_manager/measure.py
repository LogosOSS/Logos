"""Measure the production node-manager images on the same Docker engine."""

import argparse
import json
import math
import os
import statistics
import subprocess
import tempfile
from pathlib import Path


def docker(*args):
    return subprocess.check_output(["docker", *args], text=True)


def inspect_image(image):
    fields = json.loads(docker("image", "inspect", image))[0]
    return {key: fields[key] for key in ("Id", "Size", "Architecture", "Os")}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--python-image", required=True)
    parser.add_argument("--go-image", required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--rounds", default=12, type=int, help="measured rounds per block, two blocks per image")
    args = parser.parse_args()
    images = {"python": args.python_image, "go": args.go_image}
    metadata = {name: inspect_image(ref) for name, ref in images.items()}
    platform = metadata["python"]["Architecture"]
    if {item["Architecture"] for item in metadata.values()} != {platform} or any(
        item["Os"] != "linux" for item in metadata.values()
    ):
        parser.error("the two images must use the same Linux architecture")
    if args.rounds < 2:
        parser.error("at least two rounds per block are required")
    arch = f"linux/{platform}"
    blocks = []
    with tempfile.TemporaryDirectory() as work:
        binary = Path(work) / "measure"
        subprocess.run(
            ["go", "build", "-trimpath", "-o", binary, Path(__file__).with_name("container.go")],
            env={**os.environ, "GOOS": "linux", "GOARCH": platform, "CGO_ENABLED": "0"},
            check=True,
        )
        docker_cli = binary.with_name("docker")
        docker_cli.write_text("#!/bin/sh\ncase \"$1\" in version|compose) echo fixture ;; *) exit 2 ;; esac\n")
        docker_cli.chmod(0o755)
        for name in ("python", "go", "go", "python"):
            raw = docker(
                "run",
                "--rm",
                "--platform",
                arch,
                "--cpus",
                "1",
                "--memory",
                "256m",
                "--network",
                "none",
                "--read-only",
                "--cap-drop",
                "ALL",
                "--tmpfs",
                "/tmp:exec,size=16m",
                "--mount",
                f"type=bind,src={binary},dst=/measure,readonly",
                "--mount",
                f"type=bind,src={docker_cli},dst=/usr/local/bin/docker,readonly",
                "--entrypoint",
                "/measure",
                images[name],
                "-rounds",
                str(args.rounds),
                "-runtime",
                name,
            )
            blocks.append(json.loads(raw))
    summaries = {}
    regressions = []
    for metric, descriptor in blocks[0]["metrics"].items():
        rows = {}
        for runtime in images:
            values = sorted(v for b in blocks if b["runtime"] == runtime for v in b["metrics"][metric]["samples"])
            rows[runtime] = {
                "p50": round(statistics.median(values), 3),
                "p95": values[math.ceil(0.95 * len(values)) - 1],
            }
        unit = descriptor["unit"]
        base, candidate = rows["python"]["p95"], rows["go"]["p95"]
        if candidate > 1.10 * base and candidate - base > (1 if unit == "ms" else 1024):
            regressions.append(metric)
        summaries[metric] = {"unit": unit, **rows}
    report = {
        "platform": arch,
        "engine_version": docker("version", "--format", "{{.Server.Version}}").strip(),
        "cpus": 1,
        "memory_mib": 256,
        "warmups_per_block": 2,
        "rounds_per_block": args.rounds,
        "images": metadata,
        "metrics": summaries,
        "regressions": regressions,
        "blocks": blocks,
    }
    args.output.write_text(json.dumps(report, indent=2) + "\n")
    if regressions:
        raise SystemExit("Node manager performance regression in " + ", ".join(regressions))


if __name__ == "__main__":
    main()
