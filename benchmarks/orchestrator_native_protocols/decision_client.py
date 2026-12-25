"""Call the decision profile through real HTTP, worker and lane, then verify every per-question usage row."""

import argparse
import concurrent.futures
import json
import math
import os
import time
from pathlib import Path

import httpx
import psycopg2
from client import HEADERS, MODEL, PROVIDER, wait_for_lane

CHECKPOINT = "autotrust/JEV-27B-VL"
QUESTIONS = {
    "team": {"type": "choice", "criteria": {"technical": None, "billing": "Refund"}},
    "urgent": {"type": "noul"},
    "amount": {"type": "score", "criteria": ["low", "mid", "high"]},
}


def call(client, base, i):
    started = time.monotonic_ns()
    resp = client.post(
        base + "/v1/systemone",
        headers=HEADERS,
        json={"model": CHECKPOINT, "state": f"ticket {i}", "questions": QUESTIONS},
    )
    elapsed = time.monotonic_ns() - started
    if resp.status_code != 200:
        raise ValueError((resp.status_code, resp.text[:400]))
    body = resp.json()
    assert body["usage"] == {"input_tokens": 39, "output_tokens": 3} and body["model"] == CHECKPOINT
    ans = body["answers"]
    assert ans["team"]["choice"] == "technical" and ans["team"]["type"] == "choice"
    assert math.isclose(sum(ans["amount"]["probabilities"].values()), 1)
    assert 0.26 < ans["urgent"]["noul"] < 0.28 and 0.40 < ans["amount"]["score"] < 0.44
    assert ans["amount"]["legend"] == {"0": "low", "1": "mid", "2": "high"}
    return [0, elapsed]


def run(args):
    with psycopg2.connect(os.environ["LOGOS_DB_URL"]) as db, db.cursor() as cur, httpx.Client(timeout=60) as client:
        cur.execute("SELECT current_database(),coalesce(max(id),0) FROM log_entry")
        database, start = cur.fetchone()
        if not database.startswith("logos_migration_inference_"):
            raise ValueError("use a disposable per-run database")
        wait_for_lane(client, args.orchestrator)
        cur.execute(
            "INSERT INTO model_aliases(model_id,alias) SELECT id,%s FROM models WHERE name=%s", (CHECKPOINT, MODEL)
        )
        assert cur.rowcount == 1
        db.commit()
        for i in range(-args.warmup, 0):
            call(client, args.orchestrator, i)
        with concurrent.futures.ThreadPoolExecutor(max_workers=args.clients) as pool:
            since = time.monotonic_ns()
            samples = list(pool.map(lambda i: call(client, args.orchestrator, i), range(args.samples * args.blocks)))
            elapsed = time.monotonic_ns() - since
        expected = 3 * (len(samples) + args.warmup)
        for _ in range(120):
            cur.execute(
                """SELECT count(*), count(*) FILTER(WHERE l.provider_id=%s AND m.name=%s
                AND l.result_status='success' AND l.cost_finalized AND k.key_value='lg-e2e-developer-key'
                AND EXISTS (SELECT FROM usage_tokens u JOIN token_types t ON t.id=u.type_id
                  WHERE u.log_entry_id=l.id AND t.name='prompt_tokens' AND u.token_count=13)
                AND EXISTS (SELECT FROM usage_tokens u JOIN token_types t ON t.id=u.type_id
                  WHERE u.log_entry_id=l.id AND t.name='completion_tokens' AND u.token_count=1))
                FROM log_entry l LEFT JOIN models m ON m.id=l.model_id LEFT JOIN api_keys k ON k.id=l.api_key_id
                WHERE l.id>%s""",
                (PROVIDER, MODEL, start),
            )
            total, settled = cur.fetchone()
            if total == settled == expected:
                break
            time.sleep(0.05)
        else:
            raise ValueError(("ledger", total, settled, expected))
    return {"samples_ns": {"systemone": samples}, "elapsed_ns": {"systemone": elapsed}, "settled_requests": settled}


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--orchestrator", required=True)
    p.add_argument("--worker-host")
    p.add_argument("--output", type=Path, required=True)
    p.add_argument("--clients", type=int, default=4)
    p.add_argument("--samples", type=int, default=16)
    p.add_argument("--blocks", type=int, default=2)
    p.add_argument("--warmup", type=int, default=3)
    args = p.parse_args()
    args.output.write_text(json.dumps(run(args)) + "\n")
