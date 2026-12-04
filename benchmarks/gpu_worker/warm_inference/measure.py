"""Compare the Python and Go GPU worker on the public orchestration and accounting path."""

import argparse
import contextlib
import gzip
import hashlib
import json
import statistics
import subprocess
import tempfile
import uuid
from pathlib import Path

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[2]


def docker(*args):
    return subprocess.check_output(["docker", *map(str, args)], text=True).strip()


@contextlib.contextmanager
def container(name, options):
    cid = docker("run", "-d", "--name", name, *options)
    try:
        yield
    except Exception:
        subprocess.run(["docker", "logs", "--tail", "20", cid], check=False)
        raise
    finally:
        docker("rm", "-f", cid)


@contextlib.contextmanager
def database(args, name):
    docker("exec", args.db_container, "createdb", "-U", "postgres", "--template", "logos_migration_inference", name)
    try:
        yield "postgresql://postgres:root@logos-db:5432/" + name
    finally:
        docker("exec", args.db_container, "dropdb", "-U", "postgres", name)


def run(args, scratch):
    if docker("network", "inspect", "-f", "{{.Internal}}", args.network) != "true":
        raise ValueError("use an isolated E2E network")
    archive = subprocess.check_output(["git", "-C", REPO, "archive", args.base, "logos-orchestrator/src"])
    subprocess.run(["tar", "-xf", "-", "-C", scratch], input=archive, check=True)
    reference = scratch / "logos-orchestrator/src"
    runs = []
    for arm in (["python", "go", "go", "python", "python", "go"] if not args.smoke else ["go"]):
        random = uuid.uuid4().hex[:12]
        name = "warm-stack-" + random
        with database(args, "logos_migration_inference_" + random) as dsn, contextlib.ExitStack() as stack:
            common = ["--network", args.network, "--cpus", "2", "-e", "HF_HUB_OFFLINE=1"]
            controller = args.orchestrator_image
            server_code = ["-v", str(reference) + ":/app/src:ro"]
            if arm == "go" and args.native_orchestrator:
                controller = args.native_orchestrator
                server_code = []
            stack.enter_context(
                container(
                    name,
                    [
                        *common,
                        "--memory",
                        "2g",
                        "--cpuset-cpus",
                        args.controller_cpus,
                        *server_code,
                        "-e",
                        "LOGOS_DB_URL=" + dsn,
                        "-e",
                        "LOGOS_NODE_DEV_ALLOW_INSECURE_HTTP=true",
                        "-e",
                        "LOGOS_DOMAIN=localhost",
                        "-e",
                        "OMP_NUM_THREADS=2",
                        "-e",
                        "LOGOS_INTERNAL_SECRET=warm-lane-replay",
                        "-e",
                        "LOGOS_RESIDENCY_POLICY=simple",
                        "-e",
                        "LOGOS_CAPACITY_PLANNER_ENABLED=true",
                        controller,
                    ],
                )
            )
            worker = name + "-gpu"
            command = [args.worker_image]
            if arm == "go":
                command = [
                    "-v",
                    str(args.candidate.resolve()) + ":/bench-worker:ro",
                    "-v",
                    str(HERE.parent / "native_fixture.py") + ":/native_fixture.py:ro",
                    "--entrypoint",
                    "python3",
                    args.worker_image,
                    "/native_fixture.py",
                ]
            stack.enter_context(
                container(
                    worker,
                    [
                        *common,
                        "--memory",
                        "1g",
                        "--cpuset-cpus",
                        args.worker_cpus,
                        "-v",
                        str(args.aisim.resolve()) + ":/usr/local/bin/logos-aisim-lane:ro",
                        "-e",
                        "LOGOS_SIM_TIMING_PROFILE=/app/harness/gpusim/timing_profiles/dual_ada_v1.json",
                        "-e",
                        "LOGOS_SIM_TIME_FACTOR=8",
                        "-e",
                        "LOGOS_SIM_CAPABILITIES=benchmark5",
                        "-e",
                        "LOGOS_SIM_NODE_NAME=migration-inference",
                        "-e",
                        "LOGOS_ALLOW_INSECURE_HTTP=true",
                        "-e",
                        "LOGOS_API_KEY=migration-inference-fixture",
                        "-e",
                        "LOGOS_URL=http://" + name + ":8080",
                        *command,
                    ],
                )
            )
            output = scratch / (random + ".json")
            docker(
                "run",
                "--rm",
                *common,
                "--cpuset-cpus",
                args.client_cpus,
                "-e",
                "LOGOS_DB_URL=" + dsn,
                "-v",
                str(scratch) + ":/out",
                "-v",
                str(HERE / ("inventory_client.py" if (args.inventory or args.catalog) else "client.py"))
                + ":/client.py:ro",
                "--entrypoint",
                "python",
                args.orchestrator_image,
                "/client.py",
                "--orchestrator",
                "http://" + name + ":8080",
                "--worker-host",
                worker,
                "--output",
                "/out/" + output.name,
                *(["--catalog"] if args.catalog else []),
                *(["--samples", "4", "--warmup", "2", "--blocks", "1"] if args.smoke else []),
            )
            data = json.loads(output.read_text())
            print(
                (
                    f"{arm}: checked {data['checked_requests']} catalog/inventory reads"
                    if (args.inventory or args.catalog)
                    else f"{arm}: checked and settled {data['settled_requests']} requests"
                ),
                flush=True,
            )
            runs.append({"arm": arm, **data})
    return runs


def quantile(values, q):
    ordered = sorted(values)
    position = (len(ordered) - 1) * q
    low = int(position)
    return (ordered[low] + (ordered[min(low + 1, len(ordered) - 1)] - ordered[low]) * (position - low)) / 1e6


def report(args, runs):
    if args.inventory or args.catalog:
        return inventory_report(args, runs)
    rounds = []
    for run in runs:
        result = {"arm": run["arm"], "settled_requests": run["settled_requests"]}
        for metric, index in (("ttfc", 0), ("completion", 1)):
            for label, p in (("50", 0.5), ("95", 0.95), ("99", 0.99)):
                for route in ("logos", "direct"):
                    result[f"{route}_{metric}_p{label}_ms"] = quantile([v[index] for v in run["samples_ns"][route]], p)
                result[f"added_{metric}_p{label}_ms"] = (
                    result[f"logos_{metric}_p{label}_ms"] - result[f"direct_{metric}_p{label}_ms"]
                )
        for route in ("logos", "direct"):
            result[f"{route}_requests_per_second"] = len(run["samples_ns"][route]) * 1e9 / run["elapsed_ns"][route]
        rounds.append(result)
    metrics = [k for k in rounds[0] if k.endswith(("_ms", "_per_second"))]
    summary = {
        arm: {k: statistics.median(r[k] for r in rounds if r["arm"] == arm) for k in metrics}
        for arm in set(r["arm"] for r in runs)
    }
    regressions = []
    if not args.smoke:
        for metric in ("logos_ttfc_p95_ms", "logos_ttfc_p99_ms", "logos_completion_p95_ms", "logos_completion_p99_ms"):
            py, go = summary["python"][metric], summary["go"][metric]
            if go > max(py + 1, py * 1.1):
                regressions.append(metric)
        if summary["go"]["logos_requests_per_second"] < summary["python"]["logos_requests_per_second"] * 0.9:
            regressions.append("logos_requests_per_second")
    args.output.mkdir(parents=True, exist_ok=True)
    with gzip.open(args.output / "samples.json.gz", "wt") as f:
        json.dump(runs, f)
    full = {
        "base": subprocess.check_output(["git", "-C", REPO, "rev-parse", args.base], text=True).strip(),
        "rounds": rounds,
        "median": summary,
        "regressions": regressions,
        "images": {
            label: docker("image", "inspect", "-f", "{{.Id}}", name)
            for label, name in (
                ("python_controller", args.orchestrator_image),
                ("go_controller", args.native_orchestrator or args.orchestrator_image),
                ("worker_fixture", args.worker_image),
            )
        },
        "native_worker_sha256": hashlib.sha256(args.candidate.read_bytes()).hexdigest(),
        "aisim_sha256": hashlib.sha256(args.aisim.read_bytes()).hexdigest(),
        "cpu_sets": {k: getattr(args, k + "_cpus") for k in ("controller", "worker", "client")},
    }
    (args.output / "results.json").write_text(json.dumps(full, indent=2) + "\n")
    print(json.dumps(summary))
    return bool(regressions)


def inventory_report(args, runs):
    rounds = []
    for run in runs:
        timings = run["latency_ns"]
        rounds.append(
            {
                "arm": run["arm"],
                "p50_ms": quantile(timings, 0.5),
                "p95_ms": quantile(timings, 0.95),
                "p99_ms": quantile(timings, 0.99),
                "reads_per_second": len(timings) * 1e9 / run["elapsed_ns"],
                "checked_requests": run["checked_requests"],
            }
        )
    median = {
        arm: {
            key: statistics.median(r[key] for r in rounds if r["arm"] == arm)
            for key in ("p50_ms", "p95_ms", "p99_ms", "reads_per_second")
        }
        for arm in {r["arm"] for r in rounds}
    }
    regressions = []
    if not args.smoke:
        for metric in ("p95_ms", "p99_ms"):
            py, go = median["python"][metric], median["go"][metric]
            if go > max(py + 1, py * 1.1):
                regressions.append(metric)
        if median["go"]["reads_per_second"] < 0.9 * median["python"]["reads_per_second"]:
            regressions.append("reads_per_second")
    args.output.mkdir(parents=True, exist_ok=True)
    with gzip.open(args.output / "samples.json.gz", "wt") as f:
        json.dump(runs, f)
    full = {
        "base": subprocess.check_output(["git", "-C", REPO, "rev-parse", args.base], text=True).strip(),
        "median": median,
        "runs": rounds,
        "regressions": regressions,
        "cpu_sets": {k: getattr(args, k + "_cpus") for k in ("controller", "worker", "client")},
        "images": {
            k: docker("image", "inspect", "-f", "{{.Id}}", v)
            for k, v in (
                ("python_controller", args.orchestrator_image),
                ("go_controller", args.native_orchestrator or args.orchestrator_image),
                ("worker_fixture", args.worker_image),
            )
        },
        "native_worker_sha256": hashlib.sha256(args.candidate.read_bytes()).hexdigest(),
    }
    (args.output / "results.json").write_text(json.dumps(full, indent=2) + "\n")
    print(json.dumps(median))
    return bool(regressions)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("base", "network", "db-container", "worker-image", "orchestrator-image"):
        parser.add_argument("--" + name, required=True)
    for name in ("candidate", "aisim", "output"):
        parser.add_argument("--" + name, type=Path, required=True)
    parser.add_argument("--controller-cpus", default="12,13")
    parser.add_argument("--worker-cpus", default="6,7")
    parser.add_argument("--client-cpus", default="8,9")
    parser.add_argument("--native-orchestrator", help="Run this Go orchestrator image on the native arm")
    parser.add_argument(
        "--inventory", action="store_true", help="Compare the authenticated worker startup and live inventory"
    )
    parser.add_argument("--catalog", action="store_true", help="Compare the public model catalog after worker startup")
    parser.add_argument("--smoke", action="store_true")
    args = parser.parse_args()
    with tempfile.TemporaryDirectory() as temp:
        raise SystemExit(report(args, run(args, Path(temp))))
