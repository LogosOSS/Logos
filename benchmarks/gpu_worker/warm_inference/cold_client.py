"""Request a model from an empty GPU, then request the same sleeping lane."""

import argparse
import concurrent.futures
import json
import os
import time
from pathlib import Path

import httpx
import psycopg2
from client import ADMIN, HEADERS, MODEL, check_accounting, request

NODE = "/logosdb/providers/logosnode/"


def wait_for(client, base, check, description, timeout=100):
    until = time.monotonic() + timeout
    last = None
    while time.monotonic() < until:
        try:
            status = client.post(base + NODE + "status", json=ADMIN)
            if status.is_success and MODEL in status.json().get("capabilities_models", []):
                rows = client.post(base + NODE + "lanes", json=ADMIN)
                rows.raise_for_status()
                last = rows.json().get("lanes", [])
                if check(last):
                    return last
        except httpx.TransportError:
            pass
        time.sleep(0.25)
    raise TimeoutError(f"Timed out waiting for {description}. Last lanes: {last}")


def action(client, base, name, params):
    response = client.post(base + NODE + "lanes/" + name, json={**ADMIN, **params})
    response.raise_for_status()
    result = response.json()
    accepted = result.get("lane_id") == params["lane_id"] if name == "sleep" else result.get("success")
    if not accepted:
        raise ValueError(f"Worker rejected {name}: {response.text[:400]}")


def loaded(rows):
    return (
        len(rows) == 1
        and rows[0].get("model") == MODEL
        and rows[0].get("runtime_state") == "loaded"
        and rows[0].get("sleep_state") != "sleeping"
    )


def run(args):
    timings = {"load": [], "wake": []}
    lanes = []
    with (
        psycopg2.connect(os.environ["LOGOS_DB_URL"]) as db,
        db.cursor() as cur,
        httpx.Client(timeout=130) as client,
        concurrent.futures.ThreadPoolExecutor(max_workers=args.clients) as pool,
    ):
        cur.execute("SELECT current_database(),coalesce(max(id),0) FROM log_entry")
        database, start_id = cur.fetchone()
        if not database.startswith("logos_migration_inference_"):
            raise ValueError("use a disposable inference replay database")
        wait_for(client, args.orchestrator, lambda rows: not rows, "empty available worker")
        for cycle in range(args.blocks):
            if cycle:
                action(client, args.orchestrator, "apply", {"lanes": []})
                wait_for(client, args.orchestrator, lambda rows: not rows, "empty worker after removing lane")
            for phase in timings:
                if phase == "wake":
                    action(client, args.orchestrator, "sleep", {"lane_id": lanes[-1], "level": 1})
                    wait_for(
                        client,
                        args.orchestrator,
                        lambda rows: len(rows) == 1 and rows[0].get("sleep_state") == "sleeping",
                        "worker-confirmed sleep",
                    )
                futures = [pool.submit(request, client, args.orchestrator, HEADERS) for _ in range(args.clients)]
                timings[phase].extend(f.result() for f in futures)
                rows = wait_for(client, args.orchestrator, loaded, "one serving lane")
                if phase == "load":
                    lanes.append(rows[0]["lane_id"])
                elif rows[0]["lane_id"] != lanes[-1]:
                    raise ValueError("a request for a sleeping model created another lane")
        settled = check_accounting(cur, start_id, sum(map(len, timings.values())))
    return {"samples_ns": timings, "lane_ids": lanes, "settled_requests": settled}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--orchestrator", required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--clients", type=int, default=3)
    parser.add_argument("--blocks", type=int, default=3)
    args = parser.parse_args()
    args.output.write_text(json.dumps(run(args)) + "\n")
