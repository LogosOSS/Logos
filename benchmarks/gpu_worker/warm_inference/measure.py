"""Compare the Python and Go GPU worker on the public orchestration and accounting path."""

import argparse
import contextlib
import gzip
import hashlib
import json
import os
import shutil
import statistics
import subprocess
import tempfile
import uuid
from datetime import datetime, timezone
from pathlib import Path

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[2]


def docker(*args):
    return subprocess.check_output(["docker", *map(str, args)], text=True).strip()


@contextlib.contextmanager
def container(name, options, counters=None):
    if counters is not None:
        previous = set(counters.glob("covcounters.*"))
        options = ["-e", "GOCOVERDIR=/counters", "-v", f"{counters}:/counters", *options]
    cid = docker("run", "-d", "--name", name, *options)
    try:
        yield
        if counters is not None:
            # Both Go services run as PID 1 and flush counters on graceful exit.
            docker("stop", "--time", "30", cid)
            if not set(counters.glob("covcounters.*")) - previous:
                raise RuntimeError(f"No coverage written by {name}")
    except Exception:
        subprocess.run(["docker", "logs", "--tail", "160", cid], check=False)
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


@contextlib.contextmanager
def arm_receipt(args, arm, index):
    output = getattr(args, "arm_output", None)
    if output is None:
        yield
        return
    try:
        yield
    except (subprocess.CalledProcessError, ValueError, TimeoutError) as error:
        # Keep timings from independent arms when the released reference cannot
        # complete a contract. The comparison still fails on any incomplete pair.
        failure = {"arm": arm, "round": index, "error": type(error).__name__}
        if isinstance(error, subprocess.CalledProcessError):
            failure["exit_code"] = error.returncode
        (output / f"{index}-{arm}-error.json").write_text(json.dumps(failure) + "\n")


def run(args, scratch, *, workload=None, native_protocols=False, native_reference=False):
    if docker("network", "inspect", "-f", "{{.Internal}}", args.network) != "true":
        raise ValueError("use an isolated E2E network")
    coverage = getattr(args, "coverage_dir", None)
    if coverage is not None:
        if not (args.smoke and native_protocols and not args.reference_only and args.native_orchestrator):
            raise ValueError("coverage requires a native-only smoke run")
        coverage = coverage.resolve()
    paths = ["logos-orchestrator/src"]
    fixture_mounts = []
    if native_protocols:
        paths.append("logos-workernode/logos_worker_node")
        for simulated in ("gpusim/server.py", "fake_vllm/native.py", "fake_vllm/structured.py", "fake_vllm/audio.py"):
            snapshot = scratch / "harness" / simulated
            snapshot.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(REPO / "e2e/harness" / simulated, snapshot)
            fixture_mounts.extend(["-v", f"{snapshot}:/app/harness/{simulated}:ro"])
    # Native reference binaries are already in the release and nodesim images.
    if not native_reference:
        archive = subprocess.check_output(["git", "-C", REPO, "archive", args.base, *paths])
        subprocess.run(["tar", "-xf", "-", "-C", scratch], input=archive, check=True)
    runs = []
    reference, candidate = ("reference", "candidate") if native_protocols else ("python", "go")
    arms = [reference, candidate, candidate, reference, reference, candidate]
    if args.smoke or args.reference_only:
        arms = [reference] if args.reference_only else [candidate]
    client_script = "client.py"
    worker_memory = []
    if args.cold or (workload and workload.name == "lifecycle_client.py"):
        meminfo = scratch / "simulated-meminfo"
        meminfo.write_text("MemTotal: 536870912 kB\nMemAvailable: 268435456 kB\nSwapTotal: 0 kB\nSwapFree: 0 kB\n")
        worker_memory = [
            "-v",
            str(meminfo) + ":/proc/meminfo:ro",
            "-e",
            "LOGOS_SIM_HOST_RAM_AVAILABLE_MB=262144",
            "-e",
            "LOGOS_SIM_HOST_RAM_TOTAL_MB=524288",
        ]
    if args.cold:
        client_script = "switch_client.py" if getattr(args, "switch", False) else "cold_client.py"
    elif getattr(args, "cloud_peer", None):
        client_script = "cloud_client.py"
    elif args.batch_gateway:
        client_script = "batch_client.py"
    elif args.inventory or args.catalog:
        client_script = "inventory_client.py"
    # Keep every session in the same maintenance day, away from the midnight cutoff.
    nightly_zone = "Etc/GMT-6" if datetime.now(timezone.utc).hour < 12 else "Etc/GMT+6"
    for index, arm in enumerate(arms, 1):
        random = uuid.uuid4().hex[:12]
        name = "warm-stack-" + random
        with (
            arm_receipt(args, arm, index),
            database(args, "logos_migration_inference_" + random) as dsn,
            contextlib.ExitStack() as stack,
        ):
            common = ["--network", args.network, "--cpus", "2", "-e", "HF_HUB_OFFLINE=1"]
            controller = args.orchestrator_image
            server_code = [] if native_reference else ["-v", f"{scratch}/logos-orchestrator/src:/app/src:ro"]
            if arm == reference and args.reference_model:
                server_code += [
                    "-v",
                    str(args.reference_model.resolve()) + ":/opt/python-encoder:ro",
                    "-e",
                    "LOGOS_CLASSIFIER_MODEL_DIR=/opt/python-encoder",
                ]
            if arm == candidate and args.native_orchestrator:
                controller = args.native_orchestrator
                server_code = []
            if workload and workload.name == "lifecycle_client.py":
                # Both arms already have calibrated model profiles. A fresh calibration
                # competes for the only GPU in the nightly continuation replay.
                server_code += ["-e", "LOGOS_CALIB_ENABLED=false", "-e", "LOGOS_MAINTENANCE_TIMEZONE=" + nightly_zone]
            trust = []
            if getattr(args, "cloud_peer", None):
                peer = name + "-cloud"
                cert, key = scratch / "provider.pem", scratch / "provider.key"
                subprocess.run(
                    [
                        "openssl",
                        "req",
                        "-x509",
                        "-newkey",
                        "rsa:2048",
                        "-nodes",
                        "-days",
                        "1",
                        "-subj",
                        "/CN=" + peer,
                        "-addext",
                        "subjectAltName=DNS:" + peer,
                        "-keyout",
                        str(key),
                        "-out",
                        str(cert),
                    ],
                    check=True,
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.PIPE,
                )
                key.chmod(0o644)
                trust = ["-e", "SSL_CERT_FILE=/fixture-ca.pem", "-v", str(cert) + ":/fixture-ca.pem:ro"]
                stack.enter_context(
                    container(
                        peer,
                        [
                            *common,
                            "--memory",
                            "128m",
                            "--cpuset-cpus",
                            args.worker_cpus,
                            "-v",
                            str(args.cloud_peer.resolve()) + ":/peer:ro",
                            "-v",
                            str(cert) + ":/fixture-server.pem:ro",
                            "-v",
                            str(key) + ":/fixture-server.key:ro",
                            "--entrypoint",
                            "/peer",
                            args.orchestrator_image,
                            "-listen",
                            ":29100",
                            "-tls-cert",
                            "/fixture-server.pem",
                            "-tls-key",
                            "/fixture-server.key",
                        ],
                    )
                )
                subprocess.run(
                    [
                        "docker",
                        "exec",
                        "-i",
                        args.db_container,
                        "psql",
                        "-q",
                        "-v",
                        "ON_ERROR_STOP=1",
                        "-v",
                        "origin=https://" + peer + ":29100",
                        "-U",
                        "postgres",
                        "-d",
                        dsn.rsplit("/", 1)[1],
                    ],
                    input=(HERE / "cloud.sql").read_bytes(),
                    check=True,
                )
            if args.batch_gateway:
                gateway = name + "-gateway"
                stack.enter_context(
                    container(
                        gateway,
                        [
                            *common,
                            "--memory",
                            "256m",
                            "--cpuset-cpus",
                            args.controller_cpus,
                            "-e",
                            "GO_GATEWAY_POSTGRES_DSN=" + dsn + "?sslmode=disable",
                            "-e",
                            "LOGOS_INTERNAL_SECRET=warm-lane-replay",
                            "-e",
                            "LOGOS_ORCHESTRATOR_URL=http://" + name + ":8080",
                            *trust,
                            args.batch_gateway,
                        ],
                    )
                )
                server_code += ["-e", "LOGOS_INFERENCE_GATEWAY_URL=http://" + gateway + ":8081"]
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
                        *trust,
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
                    coverage / "controller" if coverage else None,
                )
            )
            worker = name + "-gpu"
            if not args.batch_gateway:
                command = [args.worker_image]
                if arm == reference and native_protocols and not native_reference:
                    command = [
                        "-v",
                        f"{scratch}/logos-workernode/logos_worker_node:/app/logos_worker_node:ro",
                        *command,
                    ]
                if arm == candidate and native_reference:
                    # Keep nodesim's GPU and memory setup identical for both Go workers.
                    command = ["-v", f"{args.candidate.resolve()}:/usr/local/bin/logos-worker:ro", *command]
                elif arm == candidate and (workload is None or native_protocols):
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
                            *worker_memory,
                            *fixture_mounts,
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
                        coverage / "worker" if coverage else None,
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
                "--user",
                f"{os.getuid()}:{os.getgid()}",
                "-e",
                "HOME=/tmp",
                "-v",
                str(HERE) + ":/replay:ro",
                *(
                    ["-v", str(workload.resolve().parent) + ":/workload:ro", "-e", "PYTHONPATH=/replay"]
                    if workload
                    else []
                ),
                "--entrypoint",
                "python",
                getattr(args, "client_image", None) or args.orchestrator_image,
                "/workload/" + workload.name if workload else "/replay/" + client_script,
                "--orchestrator",
                "http://" + name + ":8080",
                *([] if args.cold else ["--worker-host", worker]),
                "--output",
                "/out/" + output.name,
                *(["--catalog"] if args.catalog else []),
                *(["--resource"] if args.resource else []),
                *(
                    ["--clients", str(args.clients)]
                    if not (args.catalog or args.inventory or args.batch_gateway)
                    else []
                ),
                *(["--blocks", "1"] if args.cold and (args.smoke or not args.reference_only) else []),
                *(
                    ["--samples", "4", "--warmup", "2", "--blocks", "1"]
                    if args.smoke and not args.cold and not getattr(args, "media", False)
                    else []
                ),
            )
            data = json.loads(output.read_text())
            print(
                (
                    f"{arm}: checked {data['checked_requests']} API reads"
                    if (args.inventory or args.catalog or args.batch_gateway)
                    else f"{arm}: checked and settled {data['settled_requests']} requests"
                ),
                flush=True,
            )
            runs.append({"arm": arm, **data})
            if getattr(args, "arm_output", None):
                (args.arm_output / f"{index}-{arm}.json").write_text(json.dumps(runs[-1]) + "\n")
    return runs


def quantile(values, q):
    ordered = sorted(values)
    position = (len(ordered) - 1) * q
    low = int(position)
    return (ordered[low] + (ordered[min(low + 1, len(ordered) - 1)] - ordered[low]) * (position - low)) / 1e6


def report(args, runs):
    if args.cold:
        rounds = [
            {
                "arm": run["arm"],
                **{
                    f"{phase}{metric}_p{int(q * 100)}_ms": quantile([pair[index] for pair in samples], q)
                    for phase, samples in run["samples_ns"].items()
                    for metric, index in (("", 0), ("_completion", 1))
                    for q in (0.50, 0.95, 0.99)
                },
            }
            for run in runs
        ]
        medians = {
            arm: {k: statistics.median(r[k] for r in rounds if r["arm"] == arm) for k in rounds[0] if k != "arm"}
            for arm in {r["arm"] for r in runs}
        }
        failures = [
            k
            for k in medians.get("go", {})
            if k in medians.get("python", {})
            and medians["go"][k] > max(medians["python"][k] * 1.1, medians["python"][k] + 1)
        ]
        args.output.mkdir(parents=True, exist_ok=True)
        with gzip.open(args.output / "samples.json.gz", "wt") as f:
            json.dump(runs, f)
        (args.output / "results.json").write_text(
            json.dumps(
                {
                    "base": subprocess.check_output(["git", "-C", REPO, "rev-parse", args.base], text=True).strip(),
                    "clients": args.clients,
                    "cpu_sets": {role: getattr(args, role + "_cpus") for role in ("controller", "worker", "client")},
                    "images": {
                        name: docker("image", "inspect", "-f", "{{.Id}}", image)
                        for name, image in (
                            ("python_controller", args.orchestrator_image),
                            ("worker_fixture", args.worker_image),
                            ("go_controller", args.native_orchestrator),
                        )
                        if image
                    },
                    "native_worker_sha256": hashlib.sha256(args.candidate.read_bytes()).hexdigest(),
                    "aisim_sha256": hashlib.sha256(args.aisim.read_bytes()).hexdigest(),
                    "median": medians,
                    "rounds": rounds,
                    "regressions": failures,
                },
                indent=2,
            )
            + "\n"
        )
        print(json.dumps(medians))
        return bool(failures)
    if args.inventory or args.catalog or args.batch_gateway:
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
    if not (args.smoke or args.reference_only):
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
        "stream_clients": args.clients,
        "resource_mode": args.resource,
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
    if args.batch_gateway:
        full["images"]["gateway"] = docker("image", "inspect", "-f", "{{.Id}}", args.batch_gateway)
    (args.output / "results.json").write_text(json.dumps(full, indent=2) + "\n")
    print(json.dumps(summary))
    return bool(regressions)


def inventory_report(args, runs):
    rate = "requests_per_second" if getattr(args, "cloud_peer", None) else "reads_per_second"
    rounds = []
    for run in runs:
        timings = run["latency_ns"]
        rounds.append(
            {
                "arm": run["arm"],
                "p50_ms": quantile(timings, 0.5),
                "p95_ms": quantile(timings, 0.95),
                "p99_ms": quantile(timings, 0.99),
                rate: len(timings) * 1e9 / run["elapsed_ns"],
                "checked_requests": run["checked_requests"],
                **(
                    {"unselected_model_succeeded": run["unselected_model_succeeded"]}
                    if getattr(args, "cloud_peer", None)
                    else {}
                ),
            }
        )
    median = {
        arm: {
            key: statistics.median(r[key] for r in rounds if r["arm"] == arm)
            for key in ("p50_ms", "p95_ms", "p99_ms", rate)
        }
        for arm in {r["arm"] for r in rounds}
    }
    regressions = []
    if not (args.smoke or args.reference_only):
        for metric in ("p95_ms", "p99_ms"):
            py, go = median["python"][metric], median["go"][metric]
            if go > max(py + 1, py * 1.1):
                regressions.append(metric)
        if median["go"][rate] < 0.9 * median["python"][rate]:
            regressions.append(rate)
    if getattr(args, "cloud_peer", None) and any(
        r["arm"] == "go" and not r["unselected_model_succeeded"] for r in runs
    ):
        regressions.append("unselected_model_succeeded")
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
            "python_controller": docker("image", "inspect", "-f", "{{.Id}}", args.orchestrator_image),
            "go_controller": docker(
                "image", "inspect", "-f", "{{.Id}}", args.native_orchestrator or args.orchestrator_image
            ),
        },
    }
    if args.batch_gateway:
        full["images"]["gateway"] = docker("image", "inspect", "-f", "{{.Id}}", args.batch_gateway)
        if getattr(args, "cloud_peer", None):
            full["cloud_peer_sha256"] = hashlib.sha256(args.cloud_peer.read_bytes()).hexdigest()
            full["cpu_sets"]["cloud_peer"] = full["cpu_sets"]["worker"]
        del full["cpu_sets"]["worker"]
    else:
        full["images"]["worker_fixture"] = docker("image", "inspect", "-f", "{{.Id}}", args.worker_image)
        full["native_worker_sha256"] = hashlib.sha256(args.candidate.read_bytes()).hexdigest()
    (args.output / "results.json").write_text(json.dumps(full, indent=2) + "\n")
    print(json.dumps(median))
    return bool(regressions)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("base", "network", "db-container", "orchestrator-image"):
        parser.add_argument("--" + name, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--worker-image")
    parser.add_argument("--candidate", type=Path)
    parser.add_argument("--aisim", type=Path)
    parser.add_argument(
        "--clients", type=int, default=1, choices=range(1, 33), help="Concurrent streaming clients per measured block"
    )
    parser.add_argument("--controller-cpus", default="12,13")
    parser.add_argument("--worker-cpus", default="6,7")
    parser.add_argument("--client-cpus", default="8,9")
    parser.add_argument("--native-orchestrator", help="Run this Go orchestrator image on the native arm")
    parser.add_argument(
        "--inventory", action="store_true", help="Compare the authenticated worker startup and live inventory"
    )
    parser.add_argument("--catalog", action="store_true", help="Compare the public model catalog after worker startup")
    parser.add_argument(
        "--cloud-peer", type=Path, help="Compare cloud inference against the compiled gateway replay provider"
    )
    parser.add_argument("--batch-gateway", help="Compare Batch API requests using this local gateway image")
    parser.add_argument(
        "--reference-only", action="store_true", help="Record a full reference run before changing the service"
    )
    parser.add_argument(
        "--reference-model", type=Path, help="Mount the offline FP32 classifier assets for the reference orchestrator"
    )
    parser.add_argument(
        "--resource", action="store_true", help="Run the full classifier on a prompt without an explicit model"
    )
    parser.add_argument("--cold", action="store_true", help="Request an unloaded model and a sleeping lane")
    parser.add_argument("--switch", action="store_true", help="Switch between calibrated models on one occupied GPU")
    parser.add_argument("--smoke", action="store_true")
    args = parser.parse_args()
    if args.switch:
        args.cold = True
    if args.cloud_peer and not args.batch_gateway:
        parser.error("--cloud-peer needs --batch-gateway")
    if not args.batch_gateway and not all((args.worker_image, args.candidate, args.aisim)):
        parser.error("GPU workloads require --worker-image, --candidate and --aisim")
    with tempfile.TemporaryDirectory() as temp:
        raise SystemExit(report(args, run(args, Path(temp))))
