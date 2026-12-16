"""Measure reclaim on a single simulated L40S serving two calibrated Gemma models."""

import argparse
import concurrent.futures
import json
import os
from pathlib import Path

import httpx
import psycopg2
from client import HEADERS, MODEL, check_accounting, request
from cold_client import wait_for

OTHER = "google/gemma-3-12b-it"


def run(args):
    timings = {"switch": [], "restore": []}
    lanes = []
    settled = 0
    with (
        psycopg2.connect(os.environ["LOGOS_DB_URL"]) as db,
        db.cursor() as cur,
        httpx.Client(timeout=240) as client,
        concurrent.futures.ThreadPoolExecutor(max_workers=args.clients) as pool,
    ):
        cur.execute("SELECT current_database()")
        if not cur.fetchone()[0].startswith("logos_migration_inference_"):
            raise ValueError("use a disposable inference replay database")
        wait_for(client, args.orchestrator, lambda rows: not rows, "empty connected worker")
        for phase, model in (("initial", MODEL), ("switch", OTHER), ("restore", MODEL)):
            cur.execute("SELECT coalesce(max(id),0) FROM log_entry")
            start = cur.fetchone()[0]
            calls = [
                pool.submit(request, client, args.orchestrator, HEADERS, False, model) for _ in range(args.clients)
            ]
            samples = [f.result() for f in calls]
            rows = wait_for(
                client,
                args.orchestrator,
                lambda rows: [
                    lane["model"]
                    for lane in rows
                    if lane.get("runtime_state") in ("running", "loaded") and lane.get("sleep_state") != "sleeping"
                ]
                == [model],
                f"exclusive serving capacity for {model}",
            )
            lanes.append(
                [{k: lane.get(k) for k in ("lane_id", "model", "runtime_state", "sleep_state")} for lane in rows]
            )
            settled += check_accounting(cur, start, args.clients, model)
            if phase in timings:
                timings[phase] = samples
    return {"samples_ns": timings, "lane_states": lanes, "settled_requests": settled}


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--orchestrator", required=True)
    p.add_argument("--output", type=Path, required=True)
    p.add_argument("--clients", type=int, default=3)
    p.add_argument("--blocks", type=int, default=1)
    args = p.parse_args()
    args.output.write_text(json.dumps(run(args)) + "\n")
