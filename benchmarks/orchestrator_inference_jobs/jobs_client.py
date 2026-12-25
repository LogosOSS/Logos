"""Submit real asynchronous inference, verify owner-restricted polling and count the settled inference rows."""

import argparse
import concurrent.futures
import json
import os
import time
from pathlib import Path
from urllib.parse import urlsplit

import httpx
import psycopg2
from client import HEADERS, PAYLOAD, check_accounting, wait_for_lane


def run(args):
    with psycopg2.connect(os.environ["LOGOS_DB_URL"]) as db, db.cursor() as cur, httpx.Client(timeout=60) as client:
        cur.execute("SELECT current_database(),coalesce(max(id),0) FROM log_entry")
        database, start_id = cur.fetchone()
        if not database.startswith("logos_migration_inference_"):
            raise ValueError("use a disposable per-run database")
        wait_for_lane(client, args.orchestrator)
        samples = []
        ids = set()
        alternate = {"Authorization": "Bearer lg-e2e-admin-key"}

        def job(i):
            path = "/jobs/" + ("v1" if i % 2 == 0 else "openai") + "/chat/completions"
            since = time.monotonic_ns()
            reply = client.post(args.orchestrator + path, headers=HEADERS, json=PAYLOAD)
            submitted = time.monotonic_ns()
            reply.raise_for_status()
            meta = reply.json()
            jid = meta["job_id"]
            location = "/jobs/" + str(jid)
            if reply.status_code != 202 or not meta["team_id"] or urlsplit(reply.headers["Location"]).path != location:
                raise ValueError("unexpected submission receipt")
            if urlsplit(meta["status_url"]).path != location:
                raise ValueError("job URL does not match submission")
            polls = 0
            deadline = time.monotonic() + 30
            while time.monotonic() < deadline:
                poll = time.monotonic_ns()
                result = client.get(args.orchestrator + location, headers=HEADERS)
                end = time.monotonic_ns()
                result.raise_for_status()
                record = result.json()
                polls += 1
                if record["job_id"] != jid or record["team_id"] != meta["team_id"]:
                    raise ValueError("job owner changed")
                if record["status"] in ("running", "pending"):
                    if record["result"] is not None or record["error"] is not None:
                        raise ValueError("pending job leaked a result")
                    time.sleep(0.005)
                    continue
                payload = record["result"]
                if record["status"] != "success" or record["error"] is not None or payload["status_code"] != 200:
                    raise ValueError("job did not succeed")
                data = payload["data"]
                if (
                    data["choices"][0]["message"]["content"].split() != ["token"] * 4
                    or data["usage"]["completion_tokens"] != 4
                ):
                    raise ValueError("incorrect inference or usage")
                return jid, {
                    "submit_ms": (submitted - since) / 1e6,
                    "poll_ms": (end - poll) / 1e6,
                    "total_ms": (end - since) / 1e6,
                    "polls": polls,
                }
            raise TimeoutError("job did not complete")

        for i in range(args.warmup):
            jid, _ = job(i)
            ids.add(jid)
        started = time.monotonic_ns()
        with concurrent.futures.ThreadPoolExecutor(max_workers=args.clients) as pool:
            for jid, sample in pool.map(job, range(args.samples * args.blocks)):
                if jid in ids:
                    raise ValueError("duplicate job id")
                ids.add(jid)
                samples.append(sample)
        elapsed = (time.monotonic_ns() - started) / 1e9
        last = max(ids)
        if client.get(args.orchestrator + f"/jobs/{last}", headers=alternate).status_code != 403:
            raise ValueError("another key could see a completed job")
        if client.get(args.orchestrator + "/jobs/2147483647", headers=HEADERS).status_code != 404:
            raise ValueError("missing job should return 404")
        cur.execute(
            "SELECT count(*) FROM jobs WHERE id=ANY(%s) AND status='success' AND request_payload::text ILIKE %s",
            (list(ids), "%lg-e2e-developer-key%"),
        )
        if cur.fetchone()[0]:
            raise ValueError("durable queue contains a reusable client credential")
        return {
            "elapsed_s": elapsed,
            "samples": samples,
            "jobs": len(samples),
            "settled_requests": check_accounting(cur, start_id, len(ids)),
        }


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--orchestrator", required=True)
    parser.add_argument("--worker-host")
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--clients", type=int, default=4)
    parser.add_argument("--samples", type=int, default=24)
    parser.add_argument("--blocks", type=int, default=2)
    parser.add_argument("--warmup", type=int, default=3)
    args = parser.parse_args()
    args.output.write_text(json.dumps(run(args)) + "\n")
