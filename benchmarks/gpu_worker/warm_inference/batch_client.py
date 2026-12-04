"""Measure owned batch objects and scoped credentials at the orchestrator's HTTP port."""

import argparse
import asyncio
import json
import os
import time
from pathlib import Path

import httpx
import psycopg2

KEY = "lg-e2e-developer-key"
INTERNAL = {"Authorization": "Bearer warm-lane-replay"}


def seed():
    with psycopg2.connect(os.environ["LOGOS_DB_URL"]) as connection, connection.cursor() as cur:
        cur.execute("SELECT current_database()")
        if not cur.fetchone()[0].startswith("logos_migration_inference_"):
            raise ValueError("use a disposable per-run database")
        cur.execute("SELECT id,team_id,user_id FROM api_keys WHERE key_value=%s", (KEY,))
        key, team, user = cur.fetchone()
        for kind in ("file", "batch"):
            for owner in ("owned", "unowned"):
                resource_id = f"{kind}-{owner}"
                cur.execute(
                    """INSERT INTO batch_objects
                    (kind,upstream_id,execution,api_key_id,team_id,user_id,status,filename,size_bytes,settled_at)
                    VALUES(%s,%s,'logos',%s,%s,%s,'completed','test.jsonl',17,now())""",
                    (
                        kind,
                        resource_id,
                        key if owner == "owned" else None,
                        team if owner == "owned" else None,
                        user if owner == "owned" else None,
                    ),
                )
    return key


async def run(args):
    key = seed()
    async with httpx.AsyncClient(base_url=args.orchestrator, timeout=15) as client:
        for _ in range(160):
            try:
                reply = await client.get("/health")
                if reply.is_success:
                    break
            except httpx.RequestError:
                pass
            await asyncio.sleep(0.25)
        issued = await client.post("/internal/batch_credentials", headers=INTERNAL, json={"api_key_id": key})
        issued.raise_for_status()
        token = issued.json()["credential"]
        auth = {"Authorization": "Bearer " + KEY}
        for prefix in ("/v1", "/openai", "/jobs/v1", "/jobs/openai"):
            for kind, plural in (("file", "files"), ("batch", "batches")):
                listed = await client.get(prefix + "/" + plural, headers={"Authorization": "Bearer " + token})
                listed.raise_for_status()
                if [row["id"] for row in listed.json()["data"]] != [kind + "-owned"]:
                    raise ValueError("scoped batch credential returned objects from another owner")
                hidden = await client.get(prefix + "/" + plural + "/" + kind + "-unowned", headers=auth)
                if hidden.status_code != 404:
                    raise ValueError("unowned resource could be retrieved")

        async def read(i):
            kind, plural = (("file", "files"), ("batch", "batches"))[i % 2]
            start = time.monotonic_ns()
            response = await client.get("/v1/" + plural, headers=auth)
            elapsed = time.monotonic_ns() - start
            response.raise_for_status()
            if [r["id"] for r in response.json()["data"]] != [kind + "-owned"]:
                raise ValueError("invalid batch object list")
            return elapsed

        for i in range(args.warmup):
            await read(i)
        rows = []
        start = time.monotonic_ns()
        for _ in range(args.blocks):
            for i in range(0, args.samples, 8):
                rows.extend(await asyncio.gather(*(read(n) for n in range(i, min(i + 8, args.samples)))))
        return {"latency_ns": rows, "checked_requests": len(rows), "elapsed_ns": time.monotonic_ns() - start}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--orchestrator", required=True)
    parser.add_argument("--worker-host")
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--samples", type=int, default=100)
    parser.add_argument("--blocks", type=int, default=4)
    parser.add_argument("--warmup", type=int, default=50)
    args = parser.parse_args()
    args.output.write_text(json.dumps(asyncio.run(run(args))) + "\n")
