"""Check the public audio contracts, duration accounting and both log-consent levels."""

import argparse
import concurrent.futures
import hashlib
import json
import os
import time
from pathlib import Path

import httpx
import psycopg2
from client import HEADERS, MODEL, PROVIDER, wait_for_lane

SAMPLE = b"RIFF\x00\xffsynthetic-private-upload" + bytes(range(256)) * 256
SPOKEN = "Synthetic speech request"
OPERATIONS = ("transcriptions", "translations", "speech")


def request(client, base, op, level):
    headers = {**HEADERS, "Logos-Logging": level}
    url = f"{base}/v1/audio/{op}"
    start = time.monotonic_ns()
    if op == "speech":
        res = client.post(url, headers=headers, json={"model": MODEL, "input": SPOKEN, "voice": "fixture"})
        res.raise_for_status()
        media = res.headers.get("content-type", "").split(";")[0]
        exact = res.content == b"RIFF\x00\xff" + hashlib.sha256(SPOKEN.encode()).digest() and media == "audio/wav"
        receipt = {"exact": exact, "media": media, "sha256": hashlib.sha256(res.content).hexdigest()}
    else:
        res = client.post(
            url,
            headers=headers,
            data={"model": MODEL, "response_format": "verbose_json"},
            files={"file": ("sample.wav", SAMPLE, "audio/wav")},
        )
        res.raise_for_status()
        assert res.json()["text"] == op + " " + hashlib.sha256(SAMPLE).hexdigest()
    return [0, time.monotonic_ns() - start], receipt if op == "speech" else None


def run(args):
    with psycopg2.connect(os.environ["LOGOS_DB_URL"]) as db, db.cursor() as cur, httpx.Client(timeout=60) as client:
        cur.execute("SELECT current_database(),coalesce(max(id),0) FROM log_entry")
        database, start = cur.fetchone()
        assert database.startswith("logos_migration_inference_")
        wait_for_lane(client, args.orchestrator)
        samples, elapsed, speech = {}, {}, []
        for op in OPERATIONS:
            _, warmup = request(client, args.orchestrator, op, "FULL")
            since = time.monotonic_ns()
            with concurrent.futures.ThreadPoolExecutor(max_workers=args.clients) as pool:
                measured = list(pool.map(lambda _: request(client, args.orchestrator, op, "BILLING"), range(64)))
            elapsed[op] = time.monotonic_ns() - since
            samples[op] = [timing for timing, _ in measured]
            if op == "speech":
                speech = [warmup, *(receipt for _, receipt in measured)]
        expected = 65 * len(OPERATIONS)
        for _ in range(100):
            cur.execute(
                """SELECT l.privacy_level,l.input_payload,l.response_payload,l.result_status,l.cost_finalized,
                (SELECT token_count FROM usage_tokens u JOIN token_types t ON t.id=u.type_id
                  WHERE u.log_entry_id=l.id AND t.name='audio_milliseconds')
                FROM log_entry l JOIN api_keys k ON k.id=l.api_key_id JOIN models m ON m.id=l.model_id
                WHERE l.id>%s AND l.provider_id=%s AND m.name=%s AND k.key_value='lg-e2e-developer-key'""",
                (start, PROVIDER, MODEL),
            )
            logs = cur.fetchall()
            if len(logs) == expected and all(row[3] == "success" and row[4] for row in logs):
                break
            time.sleep(0.1)
        else:
            raise ValueError(f"expected {expected} finalized audio requests; found {len(logs)}")
        assert sum(row[5] == 2051 for row in logs) == 130
        full = [row for row in logs if row[0] == "FULL"]
        assert len(full) == 3 and all(i is None and o is None for level, i, o, *_ in logs if level == "BILLING")
        uploads = [row[1] for row in full if "files" in (row[1] or {})]
        assert len(uploads) == 2 and all(r["files"][0]["size"] == len(SAMPLE) for r in uploads)
        assert not any(
            "content_base64" in json.dumps(row) or "synthetic-private-upload" in json.dumps(row) for row in full
        )
        return {
            "samples_ns": samples,
            "elapsed_ns": elapsed,
            "settled_requests": len(logs),
            "metered_uploads": 130,
            "speech_contract": {
                "exact_replies": sum(row["exact"] for row in speech),
                "responses": sorted({(row["media"], row["sha256"]) for row in speech}),
            },
        }


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--orchestrator", required=True)
    parser.add_argument("--worker-host")
    parser.add_argument("--clients", type=int, default=4)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    args.output.write_text(json.dumps(run(args)) + "\n")
