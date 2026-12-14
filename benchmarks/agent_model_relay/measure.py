"""Compare the worker-side local and cloud relays with an isolated HTTPS core."""

import argparse
import gzip
import json
import math
import os
import subprocess
import tempfile
import time
import uuid
from contextlib import contextmanager
from pathlib import Path

HERE = Path(__file__).resolve().parent
FIXTURE_IMAGE = "debian:bookworm-slim@sha256:3783cc01769c7b2b1b83a5c5ad96c815348e28ed7da68e2e3687004faa906251"
NETWORK_SETUP_IMAGE = "alpine@sha256:294b683cb724975bec92580e1e685676bd4b50bda910ddb8c51d4cabeaec77e6"
KEY = "benchmark-only-worker-key-00000000000000"
IDENTITY = "00000000-0000-4000-8000-000000000001"
SCENARIOS = (("serial", 160, 1), ("concurrent", 640, 8))


def command(*args, **kwargs):
    return subprocess.check_output(args, text=True, **kwargs).strip()


def docker(*args):
    return command("docker", *args)


@contextmanager
def bridge(name):
    docker("network", "create", "--internal", name)
    try:
        yield
    finally:
        docker("network", "rm", name)


@contextmanager
def grants_volume(name):
    docker("volume", "create", name)
    try:
        yield
    finally:
        docker("volume", "rm", name)


@contextmanager
def container(name, *args):
    docker("run", "-d", "--name", name, *args)
    try:
        yield
    finally:
        docker("rm", "-f", name)


def prepare(directory, arch):
    command(
        "go",
        "build",
        "-trimpath",
        "-o",
        str(directory / "replay"),
        str(HERE / "replay.go"),
        str(HERE / "egress.go"),
        env={**os.environ, "GOOS": "linux", "GOARCH": arch, "CGO_ENABLED": "0"},
    )
    command(
        "openssl",
        "req",
        "-x509",
        "-newkey",
        "rsa:2048",
        "-nodes",
        "-days",
        "1",
        "-subj",
        "/CN=core",
        "-addext",
        "subjectAltName=DNS:core,IP:127.0.0.1,IP:93.184.216.34",
        "-keyout",
        str(directory / "key.pem"),
        "-out",
        str(directory / "cert.pem"),
        stderr=subprocess.DEVNULL,
    )
    (directory / "worker-key").write_text(KEY)
    (directory / ".worker-identity.json").write_text(json.dumps({"installation_id": IDENTITY}))


def proc_snapshot(observer):
    raw = docker("exec", observer, "sh", "-c", "cat /proc/1/stat; cat /proc/1/status; getconf CLK_TCK")
    stat, *status, ticks = raw.splitlines()
    # Ignore the process name (which can include spaces). Fields 14 and 15
    # aggregate user and system ticks for every thread of the relay process.
    fields = stat.rsplit(") ", 1)[1].split()
    rss_kib = int(next(line.split()[1] for line in status if line.startswith("VmRSS:")))
    return (int(fields[11]) + int(fields[12])) / int(ticks), rss_kib


def percentiles(values):
    ordered = sorted(values)
    return {f"p{p}": round(ordered[math.ceil(len(ordered) * p / 100) - 1] / 1000, 3) for p in (50, 95, 99)}


def fixture_affinity(args):
    """Give the two independent Go runtimes one CPU each within the existing fixture allocation."""
    if not args.isolate_peers:
        return {}
    cpus = (args.fixture_cpus or "").split(",")
    if args.service != "egress" or len(cpus) != 2 or not all(cpu.isdecimal() for cpu in cpus):
        raise ValueError("--isolate-peers requires egress and --fixture-cpus with two comma-separated CPU numbers")
    server, client = map(int, cpus)
    if server == client:
        raise ValueError("the HTTPS server and replay client need distinct CPUs")
    return {"server_cpu": server, "client_cpu": client}


def fixture_command(metadata, role):
    cpu = metadata.get(role + "_cpu")
    if cpu is None:
        return ["/data/replay"]
    return ["taskset", "--cpu-list", str(cpu), "/data/replay"]


def run_mode(args, directory, name, mode, image_id, metadata):
    relay = name + "-relay"
    fixture = name + "-core"
    observer = name + "-observer"
    egress = mode == "egress"
    if args.arm == "go":
        entry, program = "/usr/local/bin/logos-model-relay", [mode]
    elif egress:
        entry, program = "python", ["-m", "app.egress_proxy", "--worker"]
    else:
        entry, program = "python", ["-m", "app.worker_model", mode]
    core = "127.0.0.1" if egress else "core"
    network = (
        ["--network", f"container:{fixture}"]
        if egress
        else ["--network", name, "--network-alias", "sandbox-model-listener"]
    )
    options = [
        *network,
        *(["--cpuset-cpus", args.service_cpus] if args.service_cpus else []),
        "--cpus",
        "2",
        "--memory",
        "256m",
        "--cap-drop",
        "ALL",
        "--security-opt",
        "no-new-privileges",
        "--user",
        "65534:65534",
        "--read-only",
        "--no-healthcheck",
    ]
    if egress and not args.legacy_egress_grants:
        options.extend(["-v", f"{name}-grants:/grants:ro", "-e", "LOGOS_AGENT_EGRESS_GRANT_SOCKET=/grants/policy"])
    else:
        options.extend(
            [
                "-v",
                f"{directory}/cert.pem:/bench/ca.pem:ro",
                "-v",
                f"{directory}/worker-key:/bench/worker-key:ro",
                "-v",
                f"{directory}/.worker-identity.json:/bench/.worker-identity.json:ro",
                "-e",
                f"LOGOS_AGENT_CORE_URL=https://{core}:8443/api/agent",
                "-e",
                "LOGOS_AGENT_ENVIRONMENT=test",
                "-e",
                "LOGOS_AGENT_WORKER_ID=fixture",
                "-e",
                "LOGOS_AGENT_WORKER_KEY_FILE=/bench/worker-key",
                "-e",
                "SSL_CERT_FILE=/bench/ca.pem",
                "-e",
                "LOGOS_AGENT_IDENTITY_DIR=/bench",
            ]
        )

    def replay(*options):
        return docker("exec", fixture, *fixture_command(metadata, "client"), "-mode", mode, *options)

    with container(relay, *options, "--entrypoint", entry, image_id, *program):
        for attempt in range(60):
            try:
                command(
                    "docker",
                    "exec",
                    fixture,
                    *fixture_command(metadata, "client"),
                    "-mode",
                    mode,
                    "-ready",
                    stderr=subprocess.DEVNULL,
                )
                break
            except subprocess.CalledProcessError:
                if docker("inspect", "-f", "{{.State.Running}}", relay) != "true" or attempt == 59:
                    raise RuntimeError(docker("logs", relay)) from None
                time.sleep(0.25)
        if egress:
            replay("-scenario", "transfer", "-requests", "16", "-concurrency", "4")
        else:
            replay("-probe")
            replay("-requests", "64", "-concurrency", "8")
        with container(observer, "--pid", f"container:{relay}", "--network", "none", FIXTURE_IMAGE, "sleep", "180"):
            rounds = []
            evidence = args.out / f"{args.arm}-{args.round}-{mode}"
            with gzip.open(str(evidence) + ".jsonl.gz", "wt", encoding="utf-8") as file:
                scenarios = (
                    (("denied", 160, 4), ("connect", 160, 4), ("transfer", 2048, 4), ("transfer-independent", 2048, 4))
                    if egress
                    else SCENARIOS
                )
                for scenario, count, concurrent in scenarios:
                    before, _ = proc_snapshot(observer)
                    params = ["-requests", str(count), "-concurrency", str(concurrent)]
                    if egress:
                        params.extend(["-scenario", scenario])
                    result = json.loads(replay(*params))
                    after, rss = proc_snapshot(observer)
                    samples = result["samples"]
                    if [row["id"] for row in samples] != list(range(count)):
                        raise ValueError(f"{scenario} returned an incomplete sample")
                    for row in samples:
                        file.write(json.dumps({"scenario": scenario, **row}, separators=(",", ":")) + "\n")
                    rounds.append(
                        {
                            "scenario": scenario,
                            "requests": count,
                            "concurrency": concurrent,
                            "elapsed_us": result["elapsed_us"],
                            "requests_per_second": round(count * 1_000_000 / result["elapsed_us"], 2),
                            "cpu_s_per_1000": round((after - before) * 1000 / count, 3),
                            "rss_mib": round(rss / 1024, 2),
                            "elapsed_ms": percentiles([s["total_us"] for s in samples]),
                            **(
                                {}
                                if egress
                                else {
                                    "sse_first_event_ms": percentiles(
                                        [s["first_us"] for s in samples if s["id"] % 2 == 0]
                                    )
                                }
                            ),
                            **(
                                {
                                    "mib_per_second": round(count * 0.5 * 1_000_000 / result["elapsed_us"], 2),
                                    "objects_per_tunnel": result["objects_per_tunnel"],
                                }
                                if scenario.startswith("transfer")
                                else {}
                            ),
                        }
                    )
            record = {"arm": args.arm, "round": args.round, "mode": mode, **metadata, "measurements": rounds}
            evidence.with_suffix(".json").write_text(json.dumps(record, indent=2) + "\n")
            print(json.dumps(record), flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--arm", choices=("python", "go"), required=True)
    parser.add_argument("--image", required=True, help="relay image for this arm")
    parser.add_argument("--round", type=int, required=True)
    parser.add_argument("--out", type=Path, required=True)
    parser.add_argument("--service", choices=("models", "egress"), default="models")
    parser.add_argument("--service-cpus", help="pin the tested worker process to these Docker VM CPUs")
    parser.add_argument("--fixture-cpus", help="pin the HTTPS fixture and client to these Docker VM CPUs")
    parser.add_argument("--isolate-peers", action="store_true", help="use one fixture CPU per HTTPS peer")
    parser.add_argument(
        "--legacy-egress-grants", action="store_true", help="replay images that obtained grants directly from Core"
    )
    args = parser.parse_args()
    args.out.mkdir(parents=True, exist_ok=True)
    name = "logos-relay-bench-" + uuid.uuid4().hex[:12]
    image_id, arch = docker("image", "inspect", "-f", "{{.Id}} {{.Architecture}}", args.image).split()
    metadata = {
        "image_id": image_id,
        "architecture": arch,
        "relay_cpus": 2,
        "relay_memory_mib": 256,
        "service_cpuset": args.service_cpus,
        "fixture_cpuset": args.fixture_cpus,
        **fixture_affinity(args),
        "docker_version": docker("version", "-f", "{{.Server.Version}}"),
        "fixture_go": command("go", "version"),
        **({"grant_transport": "https" if args.legacy_egress_grants else "unix"} if args.service == "egress" else {}),
    }
    with tempfile.TemporaryDirectory() as temp:
        directory = Path(temp).resolve()
        prepare(directory, arch)
        if args.service == "egress":
            # The network namespace has no uplink. Only the setup process can
            # add an address to lo. The unmodified proxy keeps every IP check.
            fixture = name + "-core"
            with (
                grants_volume(name + "-grants"),
                container(
                    fixture,
                    "--network",
                    "none",
                    *(["--cpuset-cpus", args.fixture_cpus] if args.fixture_cpus else []),
                    "--cpus",
                    "2",
                    "--memory",
                    "256m",
                    "-v",
                    f"{directory}:/data:ro",
                    "-e",
                    "SSL_CERT_FILE=/data/cert.pem",
                    "-v",
                    f"{name}-grants:/grants",
                    "-e",
                    "BENCH_GRANT_SOCKET=/grants/policy",
                    FIXTURE_IMAGE,
                    "sleep",
                    "180",
                ),
            ):
                docker(
                    "run",
                    "--rm",
                    "--network",
                    f"container:{fixture}",
                    "--cap-drop",
                    "ALL",
                    "--cap-add",
                    "NET_ADMIN",
                    NETWORK_SETUP_IMAGE,
                    "ip",
                    "address",
                    "add",
                    "93.184.216.34/32",
                    "dev",
                    "lo",
                )
                routes = docker("exec", fixture, "cat", "/proc/net/route").splitlines()[1:]
                if any(route.split()[0] != "lo" for route in routes):
                    raise RuntimeError("unexpected external route in the egress fixture")
                docker("exec", "-d", fixture, *fixture_command(metadata, "server"), "-server", "-mode", "egress")
                run_mode(args, directory, name, "egress", image_id, metadata)
            return
        with (
            bridge(name),
            container(
                name + "-core",
                "--network",
                name,
                "--network-alias",
                "core",
                *(["--cpuset-cpus", args.fixture_cpus] if args.fixture_cpus else []),
                "--cpus",
                "2",
                "--memory",
                "256m",
                "-v",
                f"{directory}:/data:ro",
                "-e",
                "SSL_CERT_FILE=/data/cert.pem",
                FIXTURE_IMAGE,
                "/data/replay",
                "-server",
            ),
        ):
            for mode in ("local", "cloud"):
                run_mode(args, directory, name, mode, image_id, metadata)


if __name__ == "__main__":
    main()
