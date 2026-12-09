"""Measure the Java-facing maintenance-window and persisted workload contracts in a disposable deployment."""

import argparse
import concurrent.futures
import json
import os
import time
from pathlib import Path

import httpx
import psycopg2
from client import HEADERS, MODEL, wait_for_lane

INTERNAL = {"Authorization": "Bearer warm-lane-replay"}
BASE = "/internal/model_benchmarks/nightly/"


def run(args):
    with psycopg2.connect(os.environ["LOGOS_DB_URL"]) as db, db.cursor() as cur, httpx.Client(timeout=60) as client:
        cur.execute("SELECT current_database(),coalesce(max(id),0) FROM log_entry")
        database, start = cur.fetchone()
        if not database.startswith("logos_migration_inference_"):
            raise ValueError("use a disposable per-run database")
        wait_for_lane(client, args.orchestrator)
        prefix = args.orchestrator + BASE
        assert client.post(prefix + "window/status", json={}).status_code == 401
        before = client.post(prefix + "window/status", headers=INTERNAL, json={})
        before.raise_for_status()
        window = before.json()["window"]
        assert window["start"] == "05:00" and window["end"] == "08:00" and window["timezone"] == "Europe/Berlin"
        edit = {"start": "05:01", "end": "08:01", "expected_start": window["start"], "expected_end": window["end"]}
        changed = client.post(prefix + "window", headers=INTERNAL, json=edit)
        changed.raise_for_status()
        assert changed.json()["window"]["start"] == "05:01"
        assert client.post(prefix + "window", headers=INTERNAL, json=edit).status_code == 409
        revert = {"start": window["start"], "end": window["end"], "expected_start": "05:01", "expected_end": "08:01"}
        assert client.post(prefix + "window", headers=INTERNAL, json=revert).json()["window"] == window
        logged = client.post(
            args.orchestrator + "/v1/chat/completions",
            headers={**HEADERS, "logos-logging": "FULL"},
            json={
                "model": MODEL,
                "messages": [{"role": "user", "content": "Synthetic benchmark workload."}],
                "max_tokens": 4,
            },
        )
        logged.raise_for_status()
        for _ in range(100):
            cur.execute(
                "SELECT id FROM log_entry WHERE id>%s AND privacy_level='FULL' AND result_status='success' "
                "AND timestamp_response IS NOT NULL ORDER BY id",
                (start,),
            )
            found = cur.fetchall()
            if found:
                break
            time.sleep(0.05)
        if len(found) != 1:
            raise ValueError("expected one successful synthetic FULL request")
        selection = {"log_ids": [found[0][0]], "name": "Synthetic golden", "provenance": "synthetic"}
        stored = client.post(prefix + "workloads", headers=INTERNAL, json=selection)
        stored.raise_for_status()
        meta = stored.json()
        assert (
            meta["request_count"] == 1
            and meta["model_name"] == MODEL
            and len(meta["id"]) == 64
            and "requests" not in meta
        )
        samples, elapsed = {}, {}
        with concurrent.futures.ThreadPoolExecutor(max_workers=args.clients) as pool:
            for name, endpoint, body, expected in [
                ("window", "window/status", {}, {"window": window}),
                ("snapshot", "workloads", selection, meta),
            ]:

                def one(_):
                    start = time.monotonic_ns()
                    r = client.post(prefix + endpoint, headers=INTERNAL, json=body)
                    end = time.monotonic_ns()
                    if r.status_code != 200 or r.json() != expected:
                        raise ValueError((endpoint, r.status_code, r.text[:300]))
                    return [0, end - start]

                for i in range(args.warmup):
                    one(i)
                begin = time.monotonic_ns()
                samples[name] = list(pool.map(one, range(args.samples * args.blocks)))
                elapsed[name] = time.monotonic_ns() - begin
        cur.execute("SELECT count(*) FROM benchmark_workloads WHERE id=%s", (meta["id"],))
        assert cur.fetchone()[0] == 1
        return {
            "samples_ns": samples,
            "elapsed_ns": elapsed,
            "settled_requests": sum(map(len, samples.values())) + args.warmup * 2,
        }


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--orchestrator", required=True)
    p.add_argument("--worker-host")
    p.add_argument("--output", type=Path, required=True)
    p.add_argument("--clients", type=int, default=4)
    p.add_argument("--samples", type=int, default=64)
    p.add_argument("--blocks", type=int, default=2)
    p.add_argument("--warmup", type=int, default=6)
    a = p.parse_args()
    a.output.write_text(json.dumps(run(a)) + "\n")
