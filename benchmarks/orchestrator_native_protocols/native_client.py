"""Measure local Responses and Messages, verify native content and settle every request."""

import argparse
import concurrent.futures
import json
import os
import time
from pathlib import Path

import httpx
import psycopg2
from client import HEADERS, MODEL, check_accounting, wait_for_lane

SCENARIOS = [(api, stream) for api in ("messages", "responses") for stream in (False, True)]


def check_final(api, result, expected):
    if api == "responses":
        assert result["object"] == "response" and result["status"] == "completed"
        assert result["output"][0]["content"][0]["text"] == expected
        assert result["usage"]["total_tokens"] == 13
    else:
        assert result["type"] == "message" and result["stop_reason"] == "end_turn"
        assert result["content"][0]["text"] == expected
    assert result["model"] == MODEL and result["id"]
    assert result["usage"]["input_tokens"] == 9 and result["usage"]["output_tokens"] == 4


def probe(client, base, api, stream, index, *, recovery=False):
    root = "/v1/" if index % 2 == 0 else "/openai/"
    prompt = f"probe-{api}-{index}"
    content = [{"type": "text" if api == "messages" else "input_text", "text": prompt}]
    payload = {"model": MODEL, "stream": stream}
    if api == "messages":
        payload.update(max_tokens=4, messages=[{"role": "user", "content": content}])
    else:
        payload.update(max_output_tokens=4, input=[{"role": "user", "content": content}])
    if recovery:
        payload["metadata"] = {"logos_sim_probe": "fail_before_headers"}
    url = base + root + api
    started = time.monotonic_ns()
    if not stream:
        reply = client.post(url, headers=HEADERS, json=payload)
        end = time.monotonic_ns()
        reply.raise_for_status()
        check_final(api, reply.json(), "Received " + prompt)
        return [0, end - started]
    first, got, names, name = 0, [], [], ""
    with client.stream("POST", url, headers=HEADERS, json=payload) as reply:
        if reply.is_error:
            raise ValueError(f"{reply.status_code}: {reply.read()[:400]}")
        assert reply.headers["content-type"].startswith("text/event-stream")
        for line in reply.iter_lines():
            if line.startswith("event:"):
                name = line[6:].strip()
            elif line.startswith("data:"):
                raw = line[5:].strip()
                if raw == "[DONE]":
                    continue
                event = json.loads(raw)
                assert event["type"] == name, (name, event)
                names.append(name)
                if name in ("response.output_text.delta", "content_block_delta"):
                    text = event["delta"] if api == "responses" else event["delta"]["text"]
                    if text and not first:
                        first = time.monotonic_ns() - started
                    got.append(text)
                if name == "response.completed":
                    check_final(api, event["response"], "Received " + prompt)
                    if recovery:
                        assert event["response"]["metadata"]["logos_sim_attempt"] == "2"
                if name == "message_start":
                    assert event["message"]["usage"] == {"input_tokens": 9, "output_tokens": 0}
                if name == "message_delta":
                    assert event["usage"]["output_tokens"] == 4 and event["delta"]["stop_reason"] == "end_turn"
    end = time.monotonic_ns()
    assert first and "".join(got) == "Received " + prompt
    if api == "responses":
        assert names[0] == "response.created" and names[-1] == "response.completed"
    else:
        assert names[0] == "message_start" and names[-2:] == ["message_delta", "message_stop"]
    return [first, end - started]


def run(args):
    with psycopg2.connect(os.environ["LOGOS_DB_URL"]) as db, db.cursor() as cur, httpx.Client(timeout=60) as client:
        cur.execute("SELECT current_database(),coalesce(max(id),0) FROM log_entry")
        database, start_id = cur.fetchone()
        if not database.startswith("logos_migration_inference_"):
            raise ValueError("use a disposable per-run database")
        wait_for_lane(client, args.orchestrator)
        probe(client, args.orchestrator, "responses", True, 0, recovery=True)
        samples, elapsed = {}, {}
        with concurrent.futures.ThreadPoolExecutor(max_workers=args.clients) as pool:
            for api, stream in SCENARIOS:
                label = f"{api}_{'sse' if stream else 'json'}"
                samples[label], elapsed[label] = [], 0
                for i in range(-args.warmup, 0):
                    probe(client, args.orchestrator, api, stream, i)
                for block in range(args.blocks):
                    started = time.monotonic_ns()
                    futures = [
                        pool.submit(probe, client, args.orchestrator, api, stream, block * args.samples + i)
                        for i in range(args.samples)
                    ]
                    samples[label].extend(f.result() for f in futures)
                    elapsed[label] += time.monotonic_ns() - started
        expected = 1 + len(SCENARIOS) * (args.warmup + args.blocks * args.samples)
        settled = check_accounting(cur, start_id, expected)
        cur.execute(
            """SELECT count(*) FROM log_entry l WHERE l.id>%s
            AND EXISTS (SELECT FROM usage_tokens u JOIN token_types t ON t.id=u.type_id
              WHERE u.log_entry_id=l.id AND t.name='prompt_tokens' AND u.token_count=9)""",
            (start_id,),
        )
        if cur.fetchone()[0] != expected:
            raise ValueError("provider input tokens missing from the final ledger")
    return {"verified_recovery_attempts": 2, "settled_requests": settled, "samples_ns": samples, "elapsed_ns": elapsed}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--orchestrator", required=True)
    parser.add_argument("--worker-host", required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--clients", type=int, default=4)
    parser.add_argument("--samples", type=int, default=64)
    parser.add_argument("--blocks", type=int, default=3)
    parser.add_argument("--warmup", type=int, default=6)
    args = parser.parse_args()
    args.output.write_text(json.dumps(run(args)) + "\n")
