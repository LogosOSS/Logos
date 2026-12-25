"""Measure isolated authenticated worker status reads on an E2E-seeded database."""

import argparse
import gzip
import json
import math
import statistics
import subprocess
import tempfile
import uuid
from pathlib import Path

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[1]


def output(*args):
    return subprocess.check_output(args, text=True).strip()


def run(args, scratch):
    source = "logos-orchestrator/src"
    archive = subprocess.check_output(["git", "-C", REPO, "archive", args.base, source])
    subprocess.run(["tar", "-xf", "-", "-C", scratch], input=archive, check=True)
    name = "worker-status-" + uuid.uuid4().hex[:12]
    if output("docker", "network", "inspect", "-f", "{{.Internal}}", args.network) != "true":
        raise ValueError("use a disposable internal Docker network with the E2E database")
    common = [
        "--network",
        args.network,
        "--cpus",
        "2",
        "--cpuset-cpus",
        args.cores,
        "--memory",
        "2g",
        "-e",
        "LOGOS_DB_URL=postgresql://postgres:root@logos-db:5432/logosdb?sslmode=disable",
        "-e",
        "LOGOS_NODE_DEV_ALLOW_INSECURE_HTTP=true",
        "-e",
        "LOGOS_DOMAIN=localhost",
        "-e",
        "LOGOS_DOCS_ENABLED=1",
        "-e",
        "LOGOS_INTERNAL_SECRET=worker-replay-internal-secret",
        "-e",
        "HF_HUB_OFFLINE=1",
        "-e",
        "OMP_NUM_THREADS=2",
        "-e",
        "OPENBLAS_NUM_THREADS=2",
    ]
    runs = []
    summary = {}
    raw = []
    images = {"python": args.python_image, "go": args.go_image}
    for arm in ("python", "go", "go", "python", "python", "go"):
        extra = ["-v", f"{scratch / source}:/app/src:ro"] if arm == "python" else []
        container = output("docker", "run", "-d", "--name", name, *common, *extra, images[arm])
        try:
            data = json.loads(
                output(
                    "docker",
                    "run",
                    "--rm",
                    "--network",
                    args.network,
                    "--cpuset-cpus",
                    args.client_cores,
                    "-v",
                    f"{HERE / 'replay.py'}:/replay.py:ro",
                    "-e",
                    f"REPLAY_HOST=http://{name}:8080",
                    "-e",
                    "LOGOS_INTERNAL_SECRET=worker-replay-internal-secret",
                    "-e",
                    "LOGOS_DB_URL=postgresql://postgres:root@logos-db:5432/logosdb?sslmode=disable",
                    "-v",
                    f"{scratch / source}:/app/src:ro",
                    "--entrypoint",
                    "python",
                    args.python_image,
                    "/replay.py",
                )
            )
        except Exception:
            subprocess.run(["docker", "logs", "--tail", "20", container])
            raise
        finally:
            subprocess.run(["docker", "rm", "-f", container], check=True, stdout=subprocess.DEVNULL)
        metrics = {}
        for route, values in data.items():
            samples = sorted(values["samples_us"])
            metrics[route] = {
                **{f"p{q}_ms": samples[math.ceil(q / 100 * len(samples)) - 1] / 1000 for q in (50, 95, 99)},
                "requests_per_second": values["requests_per_second"],
            }
        raw.append({"arm": arm, "measurements": data})
        runs.append({"arm": arm, "routes": metrics})
    failures = []
    for path in runs[0]["routes"]:
        summary[path] = {
            arm: {
                k: statistics.median(r["routes"][path][k] for r in runs if r["arm"] == arm)
                for k in runs[0]["routes"][path]
            }
            for arm in images
        }
        py, native = summary[path]["python"], summary[path]["go"]
        if (
            any(native[k] > max(1.1 * py[k], py[k] + 1) for k in ("p95_ms", "p99_ms"))
            or native["requests_per_second"] < 0.9 * py["requests_per_second"]
        ):
            failures.append(path)
    args.output.mkdir(parents=True, exist_ok=True)
    with gzip.open(args.output / "samples.json.gz", "wt") as f:
        json.dump(raw, f)
    result = {
        "base": output("git", "-C", REPO, "rev-parse", args.base),
        "images": {arm: output("docker", "image", "inspect", "-f", "{{.Id}}", img) for arm, img in images.items()},
        "cores": args.cores,
        "client_cores": args.client_cores,
        "median": summary,
        "runs": runs,
        "regressions": failures,
    }
    (args.output / "results.json").write_text(json.dumps(result, indent=2) + "\n")
    print(json.dumps(summary))
    return bool(failures)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base", required=True)
    parser.add_argument("--network", required=True)
    parser.add_argument("--python-image", required=True)
    parser.add_argument("--go-image", required=True)
    parser.add_argument("--cores", default="4,5")
    parser.add_argument("--client-cores", default="2,3")
    parser.add_argument("--output", type=Path, required=True)
    with tempfile.TemporaryDirectory() as temp:
        raise SystemExit(run(parser.parse_args(), Path(temp)))
