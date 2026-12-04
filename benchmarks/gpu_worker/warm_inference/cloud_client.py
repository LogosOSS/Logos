"""Exercise both named and resource-selected cloud requests and reconcile every successful charge."""

import argparse
import asyncio
import json
import os
import time
from pathlib import Path

import httpx
import psycopg2

MODEL = "bench-cloud-model"
AUTH = {"Authorization": "Bearer lg-cloud-replay"}


async def run(args):
    with psycopg2.connect(os.environ["LOGOS_DB_URL"]) as connection, connection.cursor() as cursor:
        cursor.execute("SELECT current_database(),coalesce(max(id),0) FROM log_entry")
        database, start_id = cursor.fetchone()
        if not database.startswith("logos_migration_inference_"):
            raise ValueError("use a disposable inference replay database")
        async with httpx.AsyncClient(base_url=args.orchestrator, timeout=60, headers=AUTH) as client:
            for _ in range(120):
                try:
                    models = await client.get("/v1/models")
                    if models.is_success and MODEL in [m["id"] for m in models.json()["data"]]:
                        break
                except httpx.RequestError:
                    pass
                await asyncio.sleep(0.5)
            else:
                raise TimeoutError("orchestrator failed to advertise the synthetic cloud model")

            async def request(index, probe=False):
                prompt = f"fixture {index} 8 4 0 0 false\n" + "abc " * 8
                body = {"messages": [{"role": "user", "content": prompt}], "max_tokens": 4}
                if not probe:
                    body["model"] = MODEL
                start = time.monotonic_ns()
                reply = await client.post("/v1/chat/completions", json=body)
                elapsed = time.monotonic_ns() - start
                if (
                    probe
                    and reply.status_code in (400, 422)
                    and "provider request missing the selected model" in reply.text
                ):
                    return None
                if not reply.is_success:
                    raise RuntimeError(f"cloud request {index} failed, HTTP {reply.status_code}: {reply.text[:500]}")
                result = reply.json()
                if (
                    result.get("fixture_id") != index
                    or result.get("model") != MODEL
                    or result["usage"]["total_tokens"] != 12
                ):
                    raise ValueError(result)
                return elapsed

            # Probe model-less routing separately. The reference can select the right
            # provider but omit the selected model from the forwarded JSON.
            unpinned = await request(-args.warmup - 1, probe=True)
            for i in range(-args.warmup, 0):
                await request(i)
            latency = []
            start = time.monotonic_ns()
            for block in range(args.blocks):
                for i in range(0, args.samples, 8):
                    latency.extend(
                        await asyncio.gather(
                            *(request(block * args.samples + j) for j in range(i, min(i + 8, args.samples)))
                        )
                    )
            elapsed = time.monotonic_ns() - start
        expected = len(latency) + args.warmup + 1
        for _ in range(100):
            cursor.execute(
                """
                SELECT count(*), count(*) FILTER(WHERE l.api_key_id=344808 AND l.provider_id=344808
                    AND l.model_id=344808
                AND l.result_status='success' AND l.cost_finalized
                    AND l.input_payload IS NULL AND l.response_payload IS NULL
                AND (SELECT tk.token_count FROM usage_tokens tk JOIN token_types tt ON tt.id=tk.type_id
                    WHERE tk.log_entry_id=l.id AND tt.name='completion_tokens')=4
                AND (SELECT tk.token_count FROM usage_tokens tk JOIN token_types tt ON tt.id=tk.type_id
                    WHERE tk.log_entry_id=l.id AND tt.name='prompt_tokens')=8),
                    count(*) FILTER(WHERE l.api_key_id=344808 AND l.provider_id=344808 AND l.model_id=344808
                    AND l.result_status='error' AND l.cost_finalized)
                FROM log_entry l WHERE l.id>%s
            """,
                (start_id,),
            )
            total, correct, failed = cursor.fetchone()
            failures = int(unpinned is None)
            if total == expected and correct == expected - failures and failed == failures:
                break
            await asyncio.sleep(0.1)
        else:
            raise ValueError(f"{correct}/{total} accounted cloud calls for {expected} verified responses")
    return {
        "unselected_model_succeeded": unpinned is not None,
        "checked_requests": len(latency),
        "elapsed_ns": elapsed,
        "latency_ns": latency,
        "settled": correct,
    }


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--orchestrator", required=True)
    parser.add_argument("--output", required=True, type=Path)
    parser.add_argument("--samples", type=int, default=100)
    parser.add_argument("--blocks", type=int, default=4)
    parser.add_argument("--warmup", type=int, default=50)
    parser.add_argument("--worker-host")
    args = parser.parse_args()
    args.output.write_text(json.dumps(asyncio.run(run(args))) + "\n")
