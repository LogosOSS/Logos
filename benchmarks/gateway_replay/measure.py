"""Compare exclusively running gateways on a disposable, disk-backed Compose project."""

import argparse
import json
import math
import os
import subprocess
import sys
from pathlib import Path

import ledger_check
import stage_check

BASE = Path(__file__).resolve().parent
os.environ["GO_GATEWAY_BENCH_DB_PORT"] = "35440"
COMPOSE = ["docker", "compose", "-f", str(BASE / "compose.yaml")]


def compose(*args, **kwargs):
    return subprocess.run([*COMPOSE, *map(str, args)], check=True, text=True, **kwargs)


def inside(svc, *args):
    return compose("exec", "-T", svc, *args, stdout=subprocess.PIPE).stdout.strip()


def wait_ready(svc):
    path = "/health" if svc == "go" else "/internal/gateway_relay_stats"
    port = "28082" if svc == "go" else "28081"
    probe = (
        "import urllib.request as u,time\n"
        "for _ in range(120):\n"
        " try:\n"
        f"  u.urlopen('http://127.0.0.1:{port}{path}', timeout=1).close();break\n"
        " except OSError:time.sleep(1)\n"
        "else:raise SystemExit('gateway readiness timeout')"
    )
    inside("client", "python", "-c", probe)


def setup():
    if compose("ps", "--all", "--quiet", stdout=subprocess.PIPE).stdout.strip():
        raise SystemExit("An existing replay project is present. Use a fresh project to seed the database.")
    compose("up", "-d", "db", "valkey", "upstream")
    inside("db", "sh", "-ec", "until pg_isready -p 25439 -U postgres; do sleep 1; done")
    compose("up", "-d", "java")
    wait_ready("java")
    for name in (
        "../gateway_concurrency/seed.sql",
        "../gateway_concurrency/seed_budget.sql",
        "fixture.sql",
        "profiled_fixture.sql",
        "catalog_fixture.sql",
    ):
        with (BASE / name).open() as seed:
            compose(
                "exec",
                "-T",
                "db",
                "psql",
                "-Xq",
                "-p",
                "25439",
                "-U",
                "postgres",
                "-d",
                "logosdb",
                "-v",
                "ON_ERROR_STOP=1",
                "-v",
                "bench_budget_rows=25000",
                "-v",
                "bench_budget_unfinalized=0",
                stdin=seed,
            )


def resources(svc):
    result = {}
    for name in (svc, "db", "valkey"):
        source = inside(name, "sh", "-c", "cat /sys/fs/cgroup/cpu.stat /proc/1/status")
        result[name] = {
            row.split()[0]: int(row.split()[1])
            for row in source.splitlines()
            if row.startswith(("usage_usec ", "VmRSS:"))
        }
    return result


def measure(out, svc, scenario, rep, options):
    name = f"{rep}-{svc}-{scenario}"
    print(name, flush=True)
    low = ledger_check.mark()
    before = resources(svc)
    path = out / (name + ".jsonl")
    with path.open("x") as stream:
        compose(
            "exec",
            "-T",
            "client",
            "/binbench/replay",
            "-scenario",
            scenario,
            "-variant",
            svc,
            "-window",
            "cloud_peak",
            "-api-mix",
            "edge",
            "-round",
            rep,
            *options,
            stdout=stream,
        )
    after = resources(svc)
    high = ledger_check.mark()
    verification = json.loads(
        subprocess.check_output(
            [
                sys.executable,
                BASE / "ledger_check.py",
                "verify",
                "--low",
                str(low),
                "--high",
                str(high),
                "--requests",
                path,
            ],
            text=True,
        )
    )
    stages = stage_check.stages(low, high, expected_rows=verification["expected_cloud_rows"])
    samples = [json.loads(line) for line in path.read_text().splitlines()]
    metrics = {}
    for field in ("e2e_ms", "overhead_ms", "dispatch_ms", "first_ms"):
        ordered = sorted(sample[field] for sample in samples)
        metrics[field] = [ordered[math.ceil(len(ordered) * p) - 1] for p in (0.5, 0.95, 0.99)]
    total_cpu = sum(after[name]["usage_usec"] - counters["usage_usec"] for name, counters in before.items())
    with (out / "checks.jsonl").open("a") as file:
        file.write(
            json.dumps(
                dict(
                    round=rep,
                    variant=svc,
                    scenario=scenario,
                    ledger=verification,
                    stages=stages,
                    percentiles_ms=metrics,
                    cpu_s_per_1000=total_cpu / (1000 * len(samples)),
                    gateway_rss_mib=after[svc]["VmRSS:"] / 1024,
                )
            )
            + "\n"
        )


def run(out, svc, rep):
    other = "go" if svc == "java" else "java"
    compose("stop", other)
    compose("up", "-d", "--no-deps", "--force-recreate", svc)
    wait_ready(svc)
    port = 28081 if other == "java" else 28082
    inside("client", "python", "-c", f"import socket; assert socket.socket().connect_ex(('127.0.0.1',{port})) != 0")
    out.mkdir(parents=True, exist_ok=True)
    for name, options in [
        ("warmup", ["-arrival-speed", "4", "-service-factor", "0", "-copies", "8"]),
        ("peak", []),
        ("stress", ["-arrival-speed", "8", "-service-factor", "0", "-copies", "8", "-stream-fraction", "0.5"]),
    ]:
        measure(out, svc, name, rep, options)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["setup", "run"])
    parser.add_argument("--variant", choices=["go", "java"], default="java")
    parser.add_argument("--round", type=int, default=1)
    parser.add_argument("--out", type=Path, default=Path("samples"))
    args = parser.parse_args()
    if args.action == "setup":
        setup()
    else:
        run(args.out, args.variant, args.round)
