"""Measure the security API against a disposable PostgreSQL schema and synthetic inventory."""

import argparse
import ast
import concurrent.futures
import contextlib
import http.client
import json
import math
import statistics
import subprocess
import sys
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


def replay():
    def request(method, path, body=None, key=False):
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
            if response.status != 200:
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

        with concurrent.futures.ThreadPoolExecutor(4) as pool:
            list(pool.map(execute, range(16)))
            start = time.monotonic()
            samples = list(pool.map(execute, range(256)))
            duration = time.monotonic() - start
        times = sorted(samples)
        metrics[path] = {
            "p50_ms": statistics.median(times),
            "p95_ms": times[math.ceil(0.95 * len(times)) - 1],
            "p99_ms": times[math.ceil(0.99 * len(times)) - 1],
            "rps": len(times) / duration,
            "samples_ms": samples,
        }
    return metrics


def arm(args, tag):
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
                )
            )


def write_results(destination, rounds, baseline, candidate, fixture_cpus, api_cpus, image_ids):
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
    (destination / "results.json").write_text(json.dumps(metadata, indent=2) + "\n")
    import gzip

    with gzip.open(destination / "samples.json.gz", "wt") as file:
        json.dump(rounds, file)
    return regressions


if __name__ == "__main__":
    if len(sys.argv) == 3 and sys.argv[1] == "--write-schema":
        Path(sys.argv[2]).write_text(schema())
    elif sys.argv[1:] == ["client"]:
        print(json.dumps(replay()))
    else:
        p = argparse.ArgumentParser(description=__doc__)
        p.add_argument("--baseline", default="logos-relay-python:cfd5f149e")
        p.add_argument("--candidate")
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
        rounds = [{"image": t, "results": arm(args, t)} for t in tags]
        ids = {tag: docker("image", "inspect", "-f", "{{.Id}}", tag) for tag in set(tags)}
        failures = write_results(args.out, rounds, args.baseline, args.candidate, args.fixture_cpus, args.api_cpus, ids)
        if failures:
            raise SystemExit("Regressions: " + ", ".join(failures))
