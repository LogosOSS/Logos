"""Measure the node manager's authenticated maintenance operations on an isolated database."""

import argparse
import asyncio
import contextlib
import gzip
import json
import math
import os
import statistics
import subprocess
import sys
import tempfile
import time
import uuid
from pathlib import Path

HERE = Path(__file__).resolve().parent
PREFIX = "/logosdb/providers/logosnode/"
fixture_key = "maintenance-replay-key"


async def replay():
    import httpx
    import websockets

    async with httpx.AsyncClient(base_url=os.environ["REPLAY_HOST"], timeout=8) as client:
        for i in range(220):
            try:
                auth = await client.post(
                    PREFIX + "auth",
                    json={
                        "shared_key": fixture_key,
                        "capabilities_models": ["fixture/maintenance"],
                        "configured_models": [],
                    },
                )
                if auth.status_code == 200:
                    break
            except httpx.RequestError:
                pass
            await asyncio.sleep(0.5)
        else:
            raise RuntimeError("reference did not authenticate the synthetic worker")

        async def call(op, status, key=fixture_key, deployment="replay"):
            start = time.monotonic_ns()
            response = await client.post(
                PREFIX + "node-maintenance/" + op, json={"shared_key": key, "deployment_id": deployment}
            )
            response.raise_for_status()
            data = response.json()
            if data["status"] != status:
                raise ValueError((op, data))
            return data, (time.monotonic_ns() - start) / 1000

        async with websockets.connect(auth.json()["ws_url"]) as ws:
            await ws.send(
                json.dumps(
                    {
                        "type": "hello",
                        "worker_id": "maintenance-fixture",
                        "capabilities_models": ["fixture/maintenance"],
                        "actions": [],
                    }
                )
            )
            await ws.send(
                json.dumps(
                    {
                        "type": "status",
                        "runtime": {
                            "lanes": [
                                {
                                    "lane_id": "demo",
                                    "model": "fixture/maintenance",
                                    "active_requests": 2,
                                    "backend_metrics": {"queue_waiting": 1},
                                }
                            ]
                        },
                    }
                )
            )
            for _ in range(100):
                row, _ = await call("status", "no_lease")
                if row["first_status_received"]:
                    break
                await asyncio.sleep(0.02)
            grant, _ = await call("cordon", "granted")
            if (
                grant["drained"]
                or grant["in_flight"]["worker"] != 3
                or "fixture/maintenance" not in grant["sole_replica_models"]
            ):
                raise ValueError(grant)
            denied, _ = await call("cordon", "denied", "maintenance-peer-key", "other")
            if denied["reason"] != "another_node_in_maintenance":
                raise ValueError(denied)
            data = {}
            for op, status in [("cordon", "granted"), ("status", "leased")]:
                for _ in range(16):
                    await call(op, status)
                start = time.monotonic()
                measurements = []
                for _ in range(64):
                    for _, us in await asyncio.gather(*(call(op, status) for i in range(4))):
                        measurements.append(us)
                data[op] = {"samples_us": measurements, "rps": len(measurements) / (time.monotonic() - start)}
            await call("release", "released")
            await call("release", "no_lease")
            return data


def docker(*args, body=None):
    return subprocess.check_output(["docker", *map(str, args)], input=body, text=True).strip()


@contextlib.contextmanager
def subject(args, arm, base, db):
    tag = args.python if arm == "python" else args.candidate
    extra = ["-v", f"{base}/logos-orchestrator/src:/app/src:ro"] if arm == "python" else []
    name = "maintenance-orch-" + uuid.uuid4().hex[:12]
    docker(
        "run",
        "-d",
        "--name",
        name,
        "--network",
        args.network,
        "--cpuset-cpus",
        args.server_cpus,
        "--cpus",
        "2",
        "--memory",
        "2g",
        "-e",
        f"LOGOS_DB_URL=postgresql://postgres:root@logos-db:5432/{db}?sslmode=disable",
        "-e",
        "LOGOS_DOMAIN=localhost",
        "-e",
        "LOGOS_NODE_DEV_ALLOW_INSECURE_HTTP=true",
        "-e",
        "HF_HUB_OFFLINE=1",
        "-e",
        "OMP_NUM_THREADS=2",
        "-e",
        "OPENBLAS_NUM_THREADS=2",
        *extra,
        tag,
    )
    try:
        yield name
    finally:
        docker("rm", "-f", name)


def main(args):
    if docker("network", "inspect", "-f", "{{.Internal}}", args.network) != "true":
        raise RuntimeError("This benchmark requires an isolated E2E network")
    if not args.template.replace("_", "").isalnum():
        raise ValueError("invalid test database name")
    db = "maintenance_replay_" + uuid.uuid4().hex[:12]
    pg = ["exec", "-i", args.postgres, "psql", "-X", "-v", "ON_ERROR_STOP=1", "-U", "postgres"]
    docker(*pg, "-d", "postgres", body=f"CREATE DATABASE {db} TEMPLATE {args.template};")
    results = []
    try:
        seed = (
            "INSERT INTO providers (id,name,provider_type,base_url,privacy_level,auth_name,auth_format,api_key) "
            "VALUES(%d,'%s','logosnode','http://worker.invalid','LOCAL','','{}','%s');"
        )
        docker(
            *pg,
            "-d",
            db,
            body=seed % (346001, "maintenance-fixture", fixture_key)
            + seed % (346002, "maintenance-peer", "maintenance-peer-key"),
        )
        with tempfile.TemporaryDirectory() as scratch:
            archive = subprocess.check_output(
                ["git", "archive", args.base, "logos-orchestrator/src"], cwd=HERE.parents[1]
            )
            subprocess.run(["tar", "-xf", "-", "-C", scratch], input=archive, check=True)
            for arm in (["python"] if not args.candidate else ["python", "go", "go", "python", "python", "go"]):
                with subject(args, arm, scratch, db) as name:
                    try:
                        data = json.loads(
                            docker(
                                "run",
                                "--rm",
                                "--network",
                                args.network,
                                "--cpuset-cpus",
                                args.client_cpus,
                                "-v",
                                str(Path(__file__).resolve()) + ":/replay.py:ro",
                                "-e",
                                f"REPLAY_HOST=http://{name}:8080",
                                "--entrypoint",
                                "python",
                                args.python,
                                "/replay.py",
                                "client",
                            )
                        )
                    except Exception:
                        subprocess.run(["docker", "logs", "--tail", "10", name])
                        raise
                results.append({"arm": arm, "metrics": data})
    finally:
        docker(*pg, "-d", "postgres", body=f"DROP DATABASE {db} WITH (FORCE);")
    medians = {}
    fails = []
    for op in results[0]["metrics"]:
        arms = {}
        for arm in sorted({r["arm"] for r in results}):
            batches = [r["metrics"][op] for r in results if r["arm"] == arm]
            arms[arm] = {
                f"p{q}_ms": statistics.median(
                    sorted(x["samples_us"])[math.ceil(len(x["samples_us"]) * q / 100) - 1] / 1000 for x in batches
                )
                for q in (50, 95, 99)
            }
            arms[arm]["rps"] = statistics.median(x["rps"] for x in batches)
        medians[op] = arms
        if "go" in arms:
            for k in ("p95_ms", "p99_ms"):
                if arms["go"][k] > arms["python"][k] * 1.1 and arms["go"][k] - arms["python"][k] > 1:
                    fails.append(f"{op} {k}")
            if arms["go"]["rps"] < arms["python"]["rps"] * 0.9:
                fails.append(f"{op} throughput")
    args.out.mkdir(parents=True, exist_ok=True)
    with gzip.open(args.out / "samples.json.gz", "wt") as f:
        json.dump(results, f)
    info = {
        "medians": medians,
        "regressions": fails,
        "base": args.base,
        "python": docker("image", "inspect", "-f", "{{.Id}}", args.python),
        "candidate": docker("image", "inspect", "-f", "{{.Id}}", args.candidate) if args.candidate else None,
        "server_cpus": args.server_cpus,
        "client_cpus": args.client_cpus,
    }
    (args.out / "results.json").write_text(json.dumps(info, indent=2) + "\n")
    print(json.dumps(info))
    return bool(fails)


if __name__ == "__main__":
    if sys.argv[1:] == ["client"]:
        print(json.dumps(asyncio.run(replay())))
    else:
        p = argparse.ArgumentParser(description=__doc__)
        p.add_argument("--base", required=True)
        p.add_argument("--python", required=True)
        p.add_argument("--candidate")
        p.add_argument("--network", required=True)
        p.add_argument("--postgres", required=True)
        p.add_argument("--template", default="logos_migration_inference")
        p.add_argument("--server-cpus", default="4-5")
        p.add_argument("--client-cpus", default="2-3")
        p.add_argument("--out", type=Path, required=True)
        raise SystemExit(main(p.parse_args()))
