"""Run one short persisted nightly session against a disposable simulated worker."""

import argparse
import json
import os
import time
from contextlib import closing
from pathlib import Path

import httpx
import psycopg2
from client import ADMIN, HEADERS, MODEL, PROVIDER, check_benchmark_receipts, wait_for_lane

INTERNAL = {"Authorization": "Bearer warm-lane-replay"}
BASE = "/internal/model_benchmarks/nightly/"


def measurements(report, results):
    """Keep the evidence behind the extra confirmation job, without storing requests or job identifiers."""
    entries = [entry for entry in report if entry.get("status") == "success"]
    kinds = [entry["kind"] for entry in entries]
    if kinds not in (["baseline", "trial"], ["baseline", "trial", "confirmation"]) or len(entries) != len(results):
        raise ValueError("expected one baseline, one trial and at most one confirmation")
    trial = entries[1]
    summary = []
    for entry, (job, _, config, metrics, _, benchmark) in zip(entries, results, strict=True):
        if entry["job_id"] != job or entry["benchmark_id"] != benchmark:
            raise ValueError("the reported measurements do not match the recorded jobs")
        nightly = config["nightly"]
        if entry["parameters"] != nightly["parameters"]:
            raise ValueError("the report and measurement disagree on the tested parameters")
        if entry["kind"] == "confirmation" and (
            entry.get("confirms_benchmark_id") != trial["benchmark_id"]
            or nightly.get("confirms_benchmark_id") != trial["benchmark_id"]
            or entry["parameters"] != trial["parameters"]
        ):
            raise ValueError("the confirmation must repeat the only trial")
        latency = metrics["request_latency_ms"]["successful"]["percentiles"]
        summary.append(
            {
                "kind": entry["kind"],
                "successful_requests": metrics["request_totals"]["successful"],
                "tool": config["tool"],
                "p50_ms": latency["p50"],
                "p95_ms": latency["p95"],
                "eligible_for_selection": nightly["eligible_for_selection"],
                "selection_issues": nightly["selection_issues"],
            }
        )
    return summary


def run(args):
    dsn = os.environ["LOGOS_DB_URL"]
    # Entering a psycopg connection context opens a transaction even with
    # autocommit. The scheduler needs to see each fixture write immediately.
    with closing(psycopg2.connect(dsn)) as db, db.cursor() as cur, httpx.Client(timeout=60) as client:
        db.autocommit = True
        cur.execute("SELECT current_database(),coalesce(max(id),0) FROM log_entry")
        database, start = cur.fetchone()
        if not database.startswith("logos_migration_inference_"):
            raise ValueError("use a disposable per-run database")
        wait_for_lane(client, args.orchestrator)
        prefix = args.orchestrator + BASE

        def post(op, data):
            response = client.post(prefix + op, json=data, headers=INTERNAL)
            response.raise_for_status()
            return response.json()

        cur.execute(
            "SELECT mp.id,m.id FROM model_provider mp JOIN models m ON m.id=mp.model_id "
            "WHERE mp.provider_id=%s AND m.name=%s",
            (PROVIDER, MODEL),
        )
        pair, model_id = cur.fetchone()
        payload = {
            "model": MODEL,
            "messages": [{"role": "user", "content": "Synthetic nightly fixture"}],
            "max_tokens": 4,
        }

        def infer():
            response = client.post(
                args.orchestrator + "/v1/chat/completions", headers={**HEADERS, "logos-logging": "FULL"}, json=payload
            )
            response.raise_for_status()
            body = response.json()
            content = body["choices"][0]["message"]["content"]
            if not content or body["usage"]["completion_tokens"] != payload["max_tokens"]:
                raise ValueError("the synthetic production lane returned an incomplete answer")
            return content

        original_answer = infer()
        for _ in range(100):
            cur.execute(
                "SELECT id FROM log_entry WHERE id>%s AND privacy_level='FULL' AND result_status='success' "
                "AND timestamp_response IS NOT NULL",
                (start,),
            )
            logs = cur.fetchall()
            if logs:
                break
            time.sleep(0.05)
        if len(logs) != 1:
            raise ValueError("expected one successful source inference")
        frozen = post("workloads", {"log_ids": [logs[0][0]], "name": "Synthetic replay", "provenance": "synthetic"})
        assert frozen["model_name"] == MODEL and frozen["request_count"] == 1
        # Keep the scheduler from claiming the enabled row until the continued
        # session is fully seeded. Closing this connection also releases the lease.
        cluster_lock_id = 125500301
        cur.execute("SELECT pg_advisory_lock_shared(%s)", (cluster_lock_id,))
        window = post("window/status", {})["window"]
        # The test can start at any hour. Date and revision come from the same clock
        # and row as the scheduler. Limit the persisted wave to one candidate.
        post(
            "window",
            {"expected_start": window["start"], "expected_end": window["end"], "start": "00:00", "end": "23:59"},
        )
        post(
            "configure",
            {
                "model_provider_id": pair,
                "enabled": True,
                "expected_enabled": False,
                "workload_id": frozen["id"],
                "expected_workload_id": None,
            },
        )
        view = post("overview", {})
        candidate = next(row for row in view["schedules"] if row["model_provider_id"] == pair)
        if candidate["state"] == "blocked":
            raise ValueError(f"Nightly target is blocked: {candidate['reason']}")
        cur.execute(
            """UPDATE nightly_benchmarks SET last_run_date=(now() AT TIME ZONE %s)::date,
            last_run_window_revision=window_revision,status='continuing',
            optimizer=jsonb_build_object('nightly_session',jsonb_build_object(
            'date',((now() AT TIME ZONE %s)::date)::text,
            'window_revision',window_revision,
            'worker_id',%s::int,'worker_plan',jsonb_build_array(model_provider_id),'trial_budget',1,
            'trials_used',0,'rounds',0,'successful_configurations',0))
            WHERE model_provider_id=%s AND recovery IS NULL AND status='scheduled'""",
            (window["timezone"], window["timezone"], PROVIDER, pair),
        )
        if cur.rowcount != 1:
            raise ValueError("fixture failed to seed one continued schedule")
        with closing(psycopg2.connect(dsn)) as observer, observer.cursor() as check:
            check.execute(
                "SELECT status, recovery IS NULL, last_run_window_revision=window_revision "
                "FROM nightly_benchmarks WHERE model_provider_id=%s",
                (pair,),
            )
            if check.fetchone() != ("continuing", True, True):
                raise ValueError("the scheduler cannot see the seeded continuation")
        cur.execute("SELECT pg_advisory_unlock_shared(%s)", (cluster_lock_id,))
        started = time.monotonic_ns()
        first_journal = None
        deadline = time.monotonic() + 360
        while time.monotonic() < deadline:
            cur.execute("SELECT status,recovery,report FROM nightly_benchmarks WHERE model_provider_id=%s", (pair,))
            state, journal, report = cur.fetchone()
            if journal and first_journal is None:
                first_journal = time.monotonic_ns()
            if journal is None and state == "completed":
                break
            if state not in {"continuing", "running", "preparing", "completed"}:
                raise ValueError(("nightly state", state, report))
            time.sleep(0.025)
        else:
            cur.execute(
                "SELECT status,result_payload,error_message FROM jobs WHERE environment='model-provider-benchmark'"
            )
            jobs = cur.fetchall()
            cur.execute(
                "SELECT (SELECT count(*) FROM maintenance_benchmark),(SELECT count(*) FROM maintenance_calibration)"
            )
            raise TimeoutError((state, report, jobs, cur.fetchone(), post("overview", {}), post("window/status", {})))
        end = time.monotonic_ns()
        cur.execute(
            """SELECT j.id,j.status,b.configuration,b.metrics,b.sample_size,b.id FROM jobs j
            LEFT JOIN model_provider_benchmarks b ON b.id=(j.result_payload->>'benchmark_id')::int
            AND b.model_provider_id=%s
            WHERE environment='model-provider-benchmark' AND j.request_payload->>'nightly'='true' ORDER BY j.id""",
            (pair,),
        )
        results = cur.fetchall()
        if len(results) < 2 or first_journal is None:
            raise ValueError(("insufficient measured workloads", state, report, results))
        settled = 0
        for job, status, config, metrics, count, _ in results:
            if (
                status != "success"
                or config["workload"]["id"] != frozen["id"]
                or count != 1
                or metrics["request_totals"] != {"successful": 1, "incomplete": 0, "total": 1, "errored": 0}
            ):
                raise ValueError(("invalid measurements", state, report, results))
            settled += check_benchmark_receipts(cur, PROVIDER, model_id, job, 1 + count)
        cur.execute(
            "SELECT (optimizer->'nightly_session'->>'trials_used')::int,recovery FROM nightly_benchmarks "
            "WHERE model_provider_id=%s",
            (pair,),
        )
        assert cur.fetchone() == (1, None)
        cur.execute(
            "SELECT count(*) FROM benchmark_completion_events WHERE payload->>'model_provider_id'=%s", (str(pair),)
        )
        assert cur.fetchone()[0] == 1
        lane = client.post(args.orchestrator + "/logosdb/providers/logosnode/lanes", json=ADMIN).json()["lanes"]
        assert any(
            item["lane_id"] == "warm"
            and item["model"] == MODEL
            and item["runtime_state"] == "loaded"
            and item["sleep_state"] != "sleeping"
            for item in lane
        )
        if infer() != original_answer:
            raise ValueError("the restored lane returned a different answer")
        latency = end - first_journal
        return {
            "samples_ns": {"journal_to_restored": [[0, latency]]},
            "elapsed_ns": {"journal_to_restored": latency},
            "settled_requests": settled,
            "completed_jobs": len(results),
            "activation_wait_ns": first_journal - started,
            "restored_lane_served": True,
            "measurements": measurements(report, results),
            "adopted": any(entry.get("status") == "adopted" for entry in report),
        }


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--orchestrator", required=True)
    parser.add_argument("--output", type=Path, required=True)
    for option in ("worker-host", "clients", "samples", "warmup", "blocks"):
        parser.add_argument("--" + option)
    args = parser.parse_args()
    args.output.write_text(json.dumps(run(args)) + "\n")
