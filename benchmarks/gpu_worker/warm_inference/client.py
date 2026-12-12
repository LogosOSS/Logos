"""Measure checked first-content latency through Logos and directly on the same simulated lane."""

import argparse
import concurrent.futures
import json
import os
import time
from pathlib import Path

import httpx
import psycopg2

MODEL = "google/gemma-3-4b-it"
PROVIDER = 344503
ADMIN = {"logos_key": "lg-e2e-admin-key", "provider_id": PROVIDER}
HEADERS = {"Authorization": "Bearer lg-e2e-developer-key"}
PAYLOAD = {
    "model": MODEL,
    "messages": [{"role": "user", "content": "Benchmark probe: reply with a short fixed answer."}],
    "stream": True,
    "stream_options": {"include_usage": True},
    "max_tokens": 4,
}


def wait_for_lane(client, base):
    deadline = time.monotonic() + 120
    while time.monotonic() < deadline:
        try:
            response = client.post(base + "/logosdb/providers/logosnode/status", json=ADMIN)
            if response.is_success and MODEL in response.json()["capabilities_models"]:
                break
        except httpx.RequestError:
            pass
        time.sleep(0.5)
    else:
        raise TimeoutError("worker failed to advertise the seeded model")
    lane = {"lane_id": "warm", "model": MODEL, "gpu_devices": "0", "vllm_config": {"kv_cache_memory_bytes": "1G"}}
    applied = client.post(base + "/logosdb/providers/logosnode/lanes/apply", json={**ADMIN, "lanes": [lane]})
    applied.raise_for_status()
    if not applied.json().get("success"):
        raise ValueError(f"worker rejected warm lane: {applied.text[:500]}")
    for _ in range(300):
        rows = client.post(base + "/logosdb/providers/logosnode/lanes", json=ADMIN).json().get("lanes", [])
        for row in rows:
            if row["lane_id"] == "warm" and row["model"] == MODEL and row["runtime_state"] == "loaded":
                return int(row["port"])
        time.sleep(0.2)
    raise TimeoutError("worker failed to publish the loaded lane")


def request(client, url, headers, resource=False, model=MODEL):
    started = time.monotonic_ns()
    content, usage, done, first = "", None, False, None
    payload = {k: v for k, v in PAYLOAD.items() if not resource or k != "model"}
    if not resource:
        payload["model"] = model
    with client.stream("POST", url + "/v1/chat/completions", headers=headers, json=payload) as response:
        response.raise_for_status()
        for line in response.iter_lines():
            if not line.startswith("data:"):
                continue
            data = line[5:].strip()
            if data == "[DONE]":
                done = True
                continue
            event = json.loads(data)
            if "error" in event:
                raise ValueError(event["error"])
            if event.get("usage"):
                usage = event["usage"]
            for choice in event.get("choices", []):
                delta = (choice.get("delta") or {}).get("content") or ""
                if delta and first is None:
                    first = time.monotonic_ns() - started
                content += delta
    if (
        first is None
        or content.split() != ["token"] * 4
        or not done
        or not usage
        or usage.get("completion_tokens") != 4
    ):
        raise ValueError(f"incomplete stream: {first is not None}, {content!r}, {usage}, done={done}")
    return first, time.monotonic_ns() - started


def check_accounting(cur, start_id, expected, model=MODEL):
    for _ in range(100):
        cur.execute(
            """SELECT count(*), count(*) FILTER(WHERE l.result_status='success' AND l.cost_finalized
            AND l.provider_id=%s AND m.name=%s AND k.key_value='lg-e2e-developer-key'
            AND EXISTS (SELECT FROM usage_tokens u JOIN token_types t ON t.id=u.type_id
              WHERE u.log_entry_id=l.id AND t.name='completion_tokens' AND u.token_count=4)
            AND EXISTS (SELECT FROM usage_tokens u JOIN token_types t ON t.id=u.type_id
              WHERE u.log_entry_id=l.id AND t.name='prompt_tokens' AND u.token_count>0)) FROM log_entry l
            LEFT JOIN models m ON m.id=l.model_id LEFT JOIN api_keys k ON k.id=l.api_key_id WHERE l.id>%s""",
            (PROVIDER, model, start_id),
        )
        total, settled = cur.fetchone()
        if total == settled == expected:
            break
        time.sleep(0.1)
    else:
        raise ValueError(
            f"expected {expected} settled requests for this key, model and provider, got {settled}/{total}"
        )
    return settled


def check_benchmark_receipts(cur, provider, model_id, job, expected):
    until = time.monotonic() + 10
    while time.monotonic() < until:
        cur.execute(
            """SELECT count(*),count(*) FILTER(WHERE
              l.api_key_id IS NULL AND l.team_id IS NULL AND l.user_id IS NULL
              AND l.result_status='success' AND l.cost_finalized AND l.provider_id=%s AND l.model_id=%s
              AND l.environment='model-provider-benchmark'
              AND EXISTS (SELECT FROM usage_tokens u JOIN token_types t ON t.id=u.type_id
                  WHERE u.log_entry_id=l.id AND t.name='completion_tokens' AND u.token_count>0)
              AND EXISTS (SELECT FROM usage_tokens u JOIN token_types t ON t.id=u.type_id
                  WHERE u.log_entry_id=l.id AND t.name='prompt_tokens' AND u.token_count>0))
              FROM log_entry l WHERE l.benchmark_job_id=%s""",
            (provider, model_id, job),
        )
        settled, good = cur.fetchone()
        if settled == good == expected:
            return settled
        time.sleep(0.025)
    else:
        raise RuntimeError(f"expected {expected} finalized token receipts for this job, got {good}/{settled}")


def run(args):
    with psycopg2.connect(os.environ["LOGOS_DB_URL"]) as db, db.cursor() as cur, httpx.Client(timeout=60) as client:
        cur.execute("SELECT current_database(),coalesce(max(id),0) FROM log_entry")
        database, start_id = cur.fetchone()
        if not database.startswith("logos_migration_inference"):
            raise ValueError("use a disposable inference replay database")
        if args.resource:
            # One granted model makes the expected provider and token ledger
            # deterministic while still running semantic ranking for every call.
            cur.execute(
                """DELETE FROM team_model_permissions g USING teams t,models m
                WHERE g.team_id=t.id AND g.model_id=m.id AND t.name='e2e' AND m.name<>%s""",
                (MODEL,),
            )
            db.commit()
        port = wait_for_lane(client, args.orchestrator)
        direct = f"http://{args.worker_host}:{port}"
        samples = {"logos": [], "direct": []}
        elapsed_ns = {"logos": 0, "direct": 0}
        for name, url, headers in (("logos", args.orchestrator, HEADERS), ("direct", direct, {})):
            for _ in range(args.warmup):
                request(client, url, headers, args.resource and name == "logos")
        for _ in range(args.blocks):
            for name, url, headers, count in (
                ("logos", args.orchestrator, HEADERS, args.samples),
                ("direct", direct, {}, args.samples // 2),
            ):
                started = time.monotonic_ns()
                if args.clients == 1:
                    for _ in range(count):
                        samples[name].append(request(client, url, headers, args.resource and name == "logos"))
                else:
                    with concurrent.futures.ThreadPoolExecutor(max_workers=args.clients) as pool:
                        futures = [
                            pool.submit(request, client, url, headers, args.resource and name == "logos")
                            for _ in range(count)
                        ]
                        samples[name].extend(f.result() for f in futures)
                elapsed_ns[name] += time.monotonic_ns() - started
        expected = args.warmup + len(samples["logos"])
        settled = check_accounting(cur, start_id, expected)
    return {"settled_requests": settled, "samples_ns": samples, "elapsed_ns": elapsed_ns}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--orchestrator", required=True)
    parser.add_argument("--worker-host", required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--blocks", type=int, default=4)
    parser.add_argument("--samples", type=int, default=100)
    parser.add_argument("--resource", action="store_true")
    parser.add_argument("--clients", type=int, default=1)
    parser.add_argument("--warmup", type=int, default=50)
    args = parser.parse_args()
    args.output.write_text(json.dumps(run(args)) + "\n")
