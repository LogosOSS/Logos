"""Check ten structured inference operations through the public controller and its GPU worker."""

import argparse
import concurrent.futures
import json
import os
import time
from pathlib import Path

import httpx
import psycopg2
from client import HEADERS, MODEL, wait_for_lane

VERSIONED = ("v1/score", "v1/rerank", "v2/embed", "v2/rerank")
NATIVE = ("pooling", "score", "rerank", "classify", "tokenize", "detokenize")


def specimen(path, i):
    text = f"probe {i}?"
    if path.endswith("rerank"):
        return (
            {"query": text, "documents": ["other", text]},
            "results",
            [{"index": 1, "relevance_score": 1.0}, {"index": 0, "relevance_score": 0.0}],
        )
    if path.endswith("score"):
        return (
            {"text_1": text, "text_2": ["other", text]},
            "data",
            [{"index": 0, "object": "score", "score": 0.0}, {"index": 1, "object": "score", "score": 1.0}],
        )
    if path.endswith("embed"):
        return (
            {"texts": [text], "input_type": "search_query", "embedding_types": ["float"]},
            "embeddings",
            {"float": [[len(text), 2]]},
        )
    if path == "pooling":
        return {"input": text}, "data", [{"index": 0, "data": [len(text)]}]
    if path == "classify":
        return {"input": text}, "data", [{"index": 0, "label": "question"}]
    if path == "tokenize":
        return {"prompt": text}, "tokens", list(text.encode())
    if path == "detokenize":
        return {"tokens": list(text.encode())}, "prompt", text
    raise ValueError(path)


def exercise(client, base, mode, i):
    choices = VERSIONED if mode == "jobs" else VERSIONED + NATIVE
    path = choices[i % len(choices)]
    payload, field, expected = specimen(path, i)
    if i // len(choices) % 2:
        path = path.replace("v1/", "openai/", 1)
    target = ("/jobs/" if mode == "jobs" else "/") + path
    if mode == "jobs":
        # A job buffers its response regardless of this flag. The reference
        # materializes its log up front on this input, as in the chat job replay.
        payload["stream"] = True
    start = time.monotonic_ns()
    body = client.post(base + target, headers=HEADERS, json={"model": MODEL, **payload})
    if body.is_error:
        raise AssertionError((target, body.status_code, body.text[:400]))
    reply = body.json()
    if mode == "jobs":
        assert body.status_code == 202
        jid = reply["job_id"]
        until = time.monotonic() + 30
        while time.monotonic() < until:
            poll = client.get(base + f"/jobs/{jid}", headers=HEADERS)
            if poll.is_error:
                raise AssertionError((target, poll.status_code, poll.text[:400]))
            result = poll.json()
            if result["status"] in ("pending", "running"):
                time.sleep(0.005)
                continue
            assert result["status"] == "success" and result["result"]["status_code"] == 200, result
            reply = result["result"]["data"]
            break
        else:
            raise TimeoutError(jid)
    assert reply.get(field) == expected, (target, field, reply)
    return [0, time.monotonic_ns() - start]


def run(args):
    with psycopg2.connect(os.environ["LOGOS_DB_URL"]) as db, db.cursor() as cur, httpx.Client(timeout=60) as client:
        cur.execute("SELECT current_database(),coalesce(max(id),0) FROM log_entry")
        database, start = cur.fetchone()
        if not database.startswith("logos_migration_inference_"):
            raise ValueError("use a disposable per-run database")
        wait_for_lane(client, args.orchestrator)
        samples, elapsed = {}, {}
        with concurrent.futures.ThreadPoolExecutor(max_workers=args.clients) as pool:
            for mode in ("sync", "jobs"):
                for i in range(-args.warmup, 0):
                    exercise(client, args.orchestrator, mode, i)
                measured = []
                started = time.monotonic_ns()
                for r in pool.map(
                    lambda i: exercise(client, args.orchestrator, mode, i), range(args.samples * args.blocks)
                ):
                    measured.append(r)
                elapsed[mode] = time.monotonic_ns() - started
                samples[mode] = measured
        expected = 2 * (args.warmup + args.samples * args.blocks)
        deadline = time.monotonic() + 8
        while time.monotonic() < deadline:
            cur.execute(
                "SELECT count(*), count(*) FILTER(WHERE result_status='success' AND cost_finalized) "
                "FROM log_entry WHERE id>%s",
                (start,),
            )
            count, settled = cur.fetchone()
            if count == settled == expected:
                break
            time.sleep(0.05)
        else:
            raise AssertionError(("ledger", count, settled, expected))
        # Exercise the original non-streaming request too, outside the timing blocks.
        body, field, expected_value = specimen("v1/score", 100)
        sub = client.post(args.orchestrator + "/jobs/v1/score", headers=HEADERS, json={"model": MODEL, **body})
        assert sub.status_code == 202
        jid = sub.json()["job_id"]
        until = time.monotonic() + 15
        while time.monotonic() < until:
            poll = client.get(args.orchestrator + f"/jobs/{jid}", headers=HEADERS)
            if poll.status_code >= 400 or poll.json()["status"] == "success":
                break
            time.sleep(0.01)
        cur.execute("SELECT status, result_payload->>'status_code' FROM jobs WHERE id=%s", (jid,))
        state, inner_status = cur.fetchone()
        diagnostic = {"http": poll.status_code, "job_state": state, "upstream_status": inner_status}
        if poll.status_code == 200:
            assert poll.json()["result"]["data"][field] == expected_value
        return {
            "samples_ns": samples,
            "elapsed_ns": elapsed,
            "settled_requests": settled,
            "unstreamed_probe": diagnostic,
        }


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--orchestrator", required=True)
    p.add_argument("--worker-host")
    p.add_argument("--output", type=Path, required=True)
    p.add_argument("--clients", type=int, default=4)
    p.add_argument("--samples", type=int, default=32)
    p.add_argument("--blocks", type=int, default=2)
    p.add_argument("--warmup", type=int, default=4)
    a = p.parse_args()
    a.output.write_text(json.dumps(run(a)) + "\n")
