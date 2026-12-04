"""Exercise the gated hardware and full benchmark job lifecycle on disposable resources."""

import argparse
import concurrent.futures
import hashlib
import json
import os
import time
from pathlib import Path

import httpx
import psycopg2
from client import MODEL, PROVIDER, wait_for_lane

HEADERS = {"Authorization": "Bearer warm-lane-replay"}


def timed(fn):
    start = time.monotonic_ns()
    result = fn()
    return result, [0, time.monotonic_ns() - start]


def run(args):
    with psycopg2.connect(os.environ["LOGOS_DB_URL"]) as db, db.cursor() as cur, httpx.Client(timeout=120) as client:
        cur.execute("SELECT current_database()")
        assert cur.fetchone()[0].startswith("logos_migration_inference_")
        wait_for_lane(client, args.orchestrator)
        base = args.orchestrator + "/internal/model_benchmarks"
        cur.execute(
            "SELECT mp.id,mp.model_id FROM model_provider mp JOIN models m ON mp.model_id=m.id "
            "WHERE mp.provider_id=%s AND m.name=%s",
            (PROVIDER, MODEL),
        )
        pair, model_id = cur.fetchone()
        rows = [
            {
                "source_log_id": -i,
                "operation": "chat/completions",
                "body": {
                    "messages": [{"role": "user", "content": f"Return one short answer to sample {i}."}],
                    "max_tokens": 4,
                },
            }
            for i in range(1, 5)
        ]
        content = {"model_id": model_id, "provenance": "synthetic", "requests": rows}
        work = hashlib.sha256(
            json.dumps(content, sort_keys=True, separators=(",", ":"), ensure_ascii=False).encode()
        ).hexdigest()
        cur.execute(
            """INSERT INTO benchmark_workloads (id,name,model_id,model_name,provenance,requests,request_count)
                         VALUES(%s,'Manual replay',%s,%s,'synthetic',%s::jsonb,%s) ON CONFLICT(id) DO NOTHING""",
            (work, model_id, MODEL, json.dumps(rows), len(rows)),
        )
        db.commit()
        data = {"model_provider_id": pair}
        assert client.post(base + "/limits", json=data).status_code == 401

        def limits(_):
            res = client.post(base + "/limits", json=data, headers=HEADERS)
            res.raise_for_status()
            body = res.json()
            assert isinstance(body["gpus"], list) and isinstance(body["nightly_vllm_choices"], dict)
            return body

        for i in range(args.warmup):
            limits(i)
        since = time.monotonic_ns()
        with concurrent.futures.ThreadPoolExecutor(max_workers=args.clients) as pool:
            samples = list(pool.map(lambda i: timed(lambda: limits(i))[1], range(args.samples * args.blocks)))
        elapsed = time.monotonic_ns() - since
        settings = {
            **data,
            "workload_id": work,
            "samples": len(rows),
            "max_output_tokens": 4,
            "profile": "concurrent",
            "concurrency": 2,
        }

        def submit():
            res = client.post(base + "/run", json=settings, headers=HEADERS)
            if res.status_code != 202:
                raise ValueError((res.status_code, res.text[:500]))
            result = res.json()
            assert (
                result["provider_id"] == PROVIDER
                and result["model_provider_id"] == pair
                and result["model_name"] == MODEL
            )
            return result["job_id"]

        full_start = time.monotonic_ns()
        job, begin = timed(submit)
        conflict = client.post(base + "/run", json=settings, headers=HEADERS)
        assert conflict.status_code == 409, (conflict.status_code, conflict.text)
        unsigned = client.post(f"{base}/jobs/{job}/v1/messages", json={"model": MODEL})
        assert unsigned.status_code == 401, unsigned.text

        def finished(id):
            until = time.monotonic() + 120
            while time.monotonic() < until:
                cur.execute("SELECT status,result_payload,error_message FROM jobs WHERE id=%s", (id,))
                status, result, error = cur.fetchone()
                if status in ("success", "failed"):
                    return status, result, error
                time.sleep(0.025)
            raise TimeoutError("manual benchmark did not complete")

        status, result, error = finished(job)
        if status != "success":
            raise ValueError((status, result, error))
        elapsed_job = time.monotonic_ns() - full_start
        cur.execute(
            "SELECT dataset,sample_size,metrics FROM model_provider_benchmarks WHERE id=%s AND model_provider_id=%s",
            (result["benchmark_id"], pair),
        )
        dataset, size, metrics = cur.fetchone()
        assert dataset == "requests/" + work and size == len(rows)
        assert metrics["request_totals"] == {"successful": size, "total": size, "incomplete": 0, "errored": 0}
        assert [x["source_log_id"] for x in metrics["replay_samples"]] == [r["source_log_id"] for r in rows]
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
                (PROVIDER, model_id, job),
            )
            settled, good = cur.fetchone()
            if settled == good == 1 + size:
                break
            time.sleep(0.025)
        else:
            raise RuntimeError(f"expected {size + 1} finalized token receipts for this job, got {good}/{settled}")
        until = time.monotonic() + 5
        while time.monotonic() < until:
            cur.execute("SELECT count(*) FROM maintenance_benchmark WHERE job_id=%s", (job,))
            if cur.fetchone()[0] == 0:
                break
            time.sleep(0.01)
        cancelled = submit()
        res, cancel_time = timed(lambda: client.post(f"{base}/jobs/{cancelled}/cancel", headers=HEADERS))
        assert res.status_code == 200, res.text
        assert finished(cancelled)[0] == "failed"
        assert client.post(f"{base}/jobs/{cancelled}/cancel", headers=HEADERS).status_code == 404
        until = time.monotonic() + 15
        while time.monotonic() < until:
            cur.execute("SELECT count(*) FROM maintenance_benchmark WHERE job_id=%s", (cancelled,))
            if cur.fetchone()[0] == 0:
                break
            time.sleep(0.025)
        else:
            raise RuntimeError("cancelled job retained its worker claim")
        return {
            "samples_ns": {"hardware_limits": samples},
            "elapsed_ns": {"hardware_limits": elapsed},
            "lifecycle_ns": {"job_complete": elapsed_job, "job_submit": begin[1], "job_cancel": cancel_time[1]},
            "settled_requests": settled,
            "measured_samples": size,
            "claim_released": True,
            "unsigned": unsigned.status_code,
            "conflict": conflict.status_code,
        }


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--orchestrator", required=True)
    p.add_argument("--worker-host", required=True)
    p.add_argument("--output", type=Path, required=True)
    p.add_argument("--samples", type=int, default=128)
    p.add_argument("--blocks", type=int, default=2)
    p.add_argument("--warmup", type=int, default=24)
    p.add_argument("--clients", type=int, default=4)
    args = p.parse_args()
    args.output.write_text(json.dumps(run(args)) + "\n")
