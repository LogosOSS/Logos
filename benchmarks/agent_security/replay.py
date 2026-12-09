"""Measure the security API against a disposable PostgreSQL schema and synthetic inventory."""

import argparse
import ast
import concurrent.futures
import contextlib
import http.client
import io
import json
import math
import statistics
import subprocess
import sys
import tarfile
import tempfile
import time
import uuid
import xml.etree.ElementTree as ET
from datetime import datetime, timezone
from pathlib import Path

HERE = Path(__file__).resolve().parent


def docker(*args, body=None):
    cmd = ["docker", *[str(arg) for arg in args]]
    return subprocess.check_output(cmd, text=True, input=body).strip()


@contextlib.contextmanager
def container(name, *args):
    docker("run", "-d", "--name", name, *args)
    try:
        yield
    finally:
        docker("rm", "-f", name)


def schema():
    root = HERE.parents[1]
    fixture = ast.parse((root / "logos-agent/tests/fleet_database.py").read_text())
    queries = [
        n.value
        for n in ast.walk(fixture)
        if isinstance(n, ast.Constant) and isinstance(n.value, str) and n.value.startswith("CREATE TABLE ")
    ]
    names = next(
        ast.literal_eval(n.value)
        for n in fixture.body
        if isinstance(n, ast.Assign) and n.targets[0].id == "CHANGELOG_FILES"
    )
    for name in names:
        doc = ET.parse(root / "logos-webservice/src/main/resources/liquibase/changelog" / name)
        queries.append(doc.find(".//{http://www.liquibase.org/xml/ns/dbchangelog}sql").text)
    queries.append("INSERT INTO api_keys(key_value, team_id, is_active) VALUES ('fixture-intake-key', 24, true)")
    return ";\n".join(queries) + ";\n"


def replay(standing_facts=False):
    def request(method, path, body=None, key=False, status=200):
        conn = http.client.HTTPConnection("127.0.0.1", 8082, timeout=15)
        headers = {"Content-Type": "application/json"}
        if key:
            headers["logos-key"] = "fixture-intake-key"
        start = time.monotonic_ns()
        try:
            conn.request(method, path, body=json.dumps(body).encode() if body is not None else None, headers=headers)
            response = conn.getresponse()
            raw = response.read()
            elapsed = (time.monotonic_ns() - start) / 1e6
            if response.status != status:
                raise ValueError(f"{path}: {response.status} {raw[:500]}")
            return json.loads(raw), elapsed
        finally:
            conn.close()

    deadline = time.monotonic() + 25
    while True:
        try:
            request("GET", "/health")
            break
        except (OSError, ValueError):
            if time.monotonic() >= deadline:
                raise
            time.sleep(0.15)
    if standing_facts:
        return replay_standing_facts(request)
    now = datetime.now(timezone.utc).isoformat()
    host = {
        "kind": "vm",
        "key": "fixture-01",
        "display_name": "fixture-01",
        "packages": {"openssl": "1.0-fixture"},
        "containers": [],
    }
    request(
        "POST",
        "/security/inventory",
        {"source": "fixture", "observed_at": now, "complete": True, "hosts": [host]},
        True,
    )
    cases = [
        ("/security", False, "incidents"),
        ("/security/fleet", False, "hosts"),
        ("/security/fleet/summary", True, "armed"),
    ]
    metrics = {}
    for path, key, required in cases:

        def execute(_):
            data, elapsed = request("GET", path, key=key)
            if required not in data:
                raise ValueError((path, sorted(data)))
            return elapsed

        metrics[path] = sample(execute)
    return metrics


def sample(execute, warmup=16, count=256, clients=4):
    with concurrent.futures.ThreadPoolExecutor(clients) as pool:
        list(pool.map(execute, range(warmup)))
        start = time.monotonic()
        samples = list(pool.map(execute, range(count)))
        duration = time.monotonic() - start
    times = sorted(samples)
    return {
        "p50_ms": statistics.median(times),
        "p95_ms": times[math.ceil(0.95 * len(times)) - 1],
        "p99_ms": times[math.ceil(0.99 * len(times)) - 1],
        "rps": len(times) / duration,
        "samples_ms": samples,
    }


def replay_standing_facts(request):
    hosts = []
    for i in range(16):
        name = f"node-{i:02d}"
        hosts.append(
            {
                "key": name,
                "kind": "vm",
                "display_name": name,
                "firewall": {
                    "active": True,
                    "rules": [
                        {"action": "allow", "port": "443", "source": "192.0.2.21/24"},
                        {"action": "deny", "port": "443"},
                    ],
                },
                "containers": [
                    {
                        "name": "block",
                        "image_ref": "fixture/worker:1",
                        "image_id": "sha256:" + "a" * 64,
                        "networks": ["isolated"],
                        "published_ports": [{"container_port": 80, "host_port": 443, "host_ip": "::1"}],
                    }
                ],
            }
        )
    now = datetime.now(timezone.utc).isoformat()
    intake = {"source": "fixture", "observed_at": now, "complete": True, "hosts": hosts}
    stored, _ = request("POST", "/security/inventory", intake, key=True)
    if stored["added"] != len(hosts):
        raise ValueError(stored)
    path = "/security/fleet/notes"
    ids = []
    for host in hosts:
        body = {"host": host["key"], "fact": "The inventory fixture exposes its service on loopback."}
        note, _ = request("POST", path, body, status=201)
        if note["hosts"] != [host["key"]]:
            raise ValueError(note)
        ids.append(note["id"])
    all_hosts = [host["key"] for host in hosts]
    fact = {"image": "fixture/worker:1", "fact": "All fixture services communicate over an isolated network."}
    saved, _ = request("POST", path, fact, status=201)
    if saved["hosts"] != all_hosts:
        raise ValueError(saved)

    def list_notes(_):
        data, elapsed = request("GET", path)
        if len(data) != 17 or data[-1]["hosts"] != all_hosts:
            raise ValueError(data)
        return elapsed

    def update_note(i):
        host = hosts[i % len(hosts)]["key"]
        body = {"host": host, "fact": f"Fixture service {host} uses loopback for the published port. Sample {i}."}
        data, elapsed = request("PUT", f"{path}/{ids[i % len(hosts)]}", body)
        if data["hosts"] != [host] or data["fact"] != body["fact"]:
            raise ValueError(data)
        return elapsed

    def create_delete(_):
        result, first = request("POST", path, fact, status=201)
        if result["hosts"] != all_hosts:
            raise ValueError(result)
        result, last = request("DELETE", f"{path}/{result['id']}")
        if result != {"ok": True}:
            raise ValueError(result)
        return first + last

    def submit_inventory(_):
        # A newer observation exercises normalized firewall, port and network persistence.
        intake["observed_at"] = datetime.now(timezone.utc).isoformat()
        result, elapsed = request("POST", "/security/inventory", intake, key=True)
        if result["updated"] != 0:
            raise ValueError(result)
        return elapsed

    return {
        "list 17 scoped notes": sample(list_notes),
        "update scoped note": sample(update_note, 8, 64),
        "create and delete image note": sample(create_delete, 8, 64),
        "ingest 16 host exposures": sample(submit_inventory, 4, 32, 1),
    }


def arm(args, tag, baseline_source=None):
    name = "logos-security-replay-" + uuid.uuid4().hex[:12]
    with container(
        name,
        "--network",
        "none",
        "--cpuset-cpus",
        args.fixture_cpus,
        "--tmpfs",
        "/var/lib/postgresql/data",
        "-e",
        "POSTGRES_PASSWORD=fixture",
        args.postgres,
    ):
        for i in range(60):
            if (
                subprocess.run(
                    ["docker", "exec", name, "pg_isready", "-h", "127.0.0.1", "-U", "postgres"], capture_output=True
                ).returncode
                == 0
            ):
                break
            time.sleep(0.25)
        docker(
            "exec",
            "-i",
            "-e",
            "PGPASSWORD=fixture",
            name,
            "psql",
            "-h",
            "127.0.0.1",
            "-U",
            "postgres",
            "-v",
            "ON_ERROR_STOP=1",
            "-q",
            body=schema(),
        )
        env = []
        for setting in [
            "DB_HOST=127.0.0.1",
            "DB_USER=postgres",
            "DB_NAME=postgres",
            "DB_PASSWORD=fixture",
            "LOGOS_AGENT_DEV_MODE=true",
            "LOGOS_AGENT_AUTH_DISABLED=true",
            "LOGOS_AGENT_SECURITY_INGEST_TEAM_ID=24",
            "LOGOS_AGENT_SECURITY_FEEDS_ENABLED=false",
            "LOGOS_AGENT_SECURITY_ENABLED=false",
            "LOGOS_AGENT_TRIGGERS_ENABLED=false",
        ]:
            env += ["-e", setting]
        if tag == args.baseline and baseline_source:
            env += ["-v", str(baseline_source.resolve()) + ":/srv/app:ro"]
        cmd = (
            [tag]
            if tag != args.baseline
            else [
                "--entrypoint",
                "uvicorn",
                tag,
                "app.main:app",
                "--host",
                "127.0.0.1",
                "--port",
                "8082",
                "--lifespan",
                "off",
                "--no-access-log",
            ]
        )
        with container(
            name + "-api",
            "--network",
            "container:" + name,
            "--cpuset-cpus",
            args.api_cpus,
            "--cpus",
            "1",
            "--memory",
            "768m",
            *env,
            *cmd,
        ):
            return json.loads(
                docker(
                    "run",
                    "--rm",
                    "--network",
                    "container:" + name,
                    "--cpuset-cpus",
                    args.fixture_cpus,
                    "-v",
                    str(Path(__file__).resolve()) + ":/replay.py:ro",
                    "--entrypoint",
                    "python3",
                    args.baseline,
                    "/replay.py",
                    "client",
                    *(["--standing-facts"] if args.standing_facts else []),
                )
            )


def write_results(destination, rounds, baseline, candidate, fixture_cpus, api_cpus, image_ids, revision=None):
    medians = {}
    regressions = []
    for path in rounds[0]["results"]:
        arms = {}
        for tag in dict.fromkeys(row["image"] for row in rounds):
            runs = [r["results"][path] for r in rounds if r["image"] == tag]
            arms[tag] = {k: statistics.median(v[k] for v in runs) for k in ("p50_ms", "p95_ms", "p99_ms", "rps")}
        medians[path] = arms
        if candidate:
            ref, now = arms[baseline], arms[candidate]
            for metric in ("p95_ms", "p99_ms"):
                if now[metric] > ref[metric] * 1.10 and now[metric] - ref[metric] > 1:
                    regressions.append(f"{path} {metric}")
            if now["rps"] < ref["rps"] * 0.9:
                regressions.append(f"{path} throughput")
    destination.mkdir(parents=True, exist_ok=True)
    metadata = {
        "baseline": baseline,
        "candidate": candidate,
        "image_ids": image_ids,
        "fixture_cpus": fixture_cpus,
        "api_cpus": api_cpus,
        "medians": medians,
        "regressions": regressions,
    }
    if revision:
        metadata["baseline_app_revision"] = revision
    (destination / "results.json").write_text(json.dumps(metadata, indent=2) + "\n")
    import gzip

    with gzip.open(destination / "samples.json.gz", "wt") as file:
        json.dump(rounds, file)
    return regressions


if __name__ == "__main__":
    if len(sys.argv) == 3 and sys.argv[1] == "--write-schema":
        Path(sys.argv[2]).write_text(schema())
    elif sys.argv[1:] in (["client"], ["client", "--standing-facts"]):
        print(json.dumps(replay("--standing-facts" in sys.argv)))
    else:
        p = argparse.ArgumentParser(description=__doc__)
        p.add_argument("--baseline", default="logos-relay-python:cfd5f149e")
        p.add_argument("--candidate")
        p.add_argument(
            "--baseline-revision", help="Mount logos-agent/app from this Git revision into the reference image"
        )
        p.add_argument(
            "--standing-facts", action="store_true", help="Exercise scoped notes and host exposure inventories"
        )
        p.add_argument("--postgres", default="postgres:17.12-trixie")
        p.add_argument("--fixture-cpus", default="10")
        p.add_argument("--api-cpus", default="11")
        p.add_argument("--out", type=Path, required=True)
        args = p.parse_args()
        tags = (
            [args.baseline]
            if not args.candidate
            else [args.baseline, args.candidate, args.candidate, args.baseline, args.baseline, args.candidate]
        )
        revision = None
        with tempfile.TemporaryDirectory(prefix="logos-security-replay-") as directory:
            app = None
            if args.baseline_revision:
                git = ["git", "-C", str(HERE.parents[1])]
                revision = subprocess.check_output(
                    [*git, "rev-parse", "--verify", "--end-of-options", args.baseline_revision + "^{commit}"], text=True
                ).strip()
                app = Path(directory) / "app"
                app.mkdir()
                archive = subprocess.check_output([*git, "archive", revision + ":logos-agent/app"])
                with tarfile.open(fileobj=io.BytesIO(archive)) as files:
                    files.extractall(app, filter="data")
            rounds = [{"image": t, "results": arm(args, t, app)} for t in tags]
        ids = {tag: docker("image", "inspect", "-f", "{{.Id}}", tag) for tag in set(tags)}
        failures = write_results(
            args.out, rounds, args.baseline, args.candidate, args.fixture_cpus, args.api_cpus, ids, revision
        )
        if failures:
            raise SystemExit("Regressions: " + ", ".join(failures))
