"""Illustrative request workload for the isolated documentation stack; no GPU measurements."""

import json
import os
from datetime import datetime, time, timezone
from zoneinfo import ZoneInfo

import psycopg2
from psycopg2.extras import Json, RealDictCursor

from logos.benchmarks.completion import notification_message, result
from logos.benchmarks.optimization import SELECTION_POLICY, context, median_latency, p95_latency
from logos.benchmarks.workloads import build_snapshot

if os.environ.get("LOGOS_DOCS_ENABLED") != "true":
    raise SystemExit("Run only in the isolated documentation orchestrator")

with psycopg2.connect(os.environ["LOGOS_DB_URL"]) as db:
    with db.cursor(cursor_factory=RealDictCursor) as cursor:
        cursor.execute(
            "SELECT mp.id AS pair_id, mp.provider_id, p.name AS provider_name, m.id, m.name FROM model_provider mp "
            "JOIN providers p ON p.id = mp.provider_id JOIN models m ON m.id = mp.model_id "
            "WHERE p.name = 'Docs Local Worker' AND m.name = 'llama-3.1-8b-instruct'"
        )
        model = cursor.fetchone()
        if not model:
            raise SystemExit("Apply role-screenshots.sql first")
        cursor.execute(
            "INSERT INTO providers (name, base_url, provider_type, privacy_level, auth_name, auth_format) "
            "SELECT 'Docs Secondary Worker', base_url, provider_type, privacy_level, auth_name, auth_format "
            "FROM providers WHERE id = %s "
            "AND NOT EXISTS (SELECT 1 FROM providers WHERE name = 'Docs Secondary Worker')",
            (model["provider_id"],),
        )
        cursor.execute(
            "INSERT INTO model_provider (provider_id, model_id) "
            "SELECT id, %s FROM providers WHERE name = 'Docs Secondary Worker' "
            "ON CONFLICT (model_id, provider_id) DO NOTHING",
            (model["id"],),
        )
        rows = [
            {
                "id": index,
                "model_id": model["id"],
                "model_name": model["name"],
                "privacy_level": "FULL",
                "result_status": "success",
                "input_payload": {
                    "messages": [
                        {"role": "user", "content": f"Synthetic documentation task {index}: explain a transaction."}
                    ],
                    "temperature": 0.2,
                },
            }
            for index in range(1, 11)
        ]
        workload = build_snapshot(rows, "Coding pilot", "synthetic")
        cursor.execute(
            "SELECT min(recorded_at) AS frozen_at FROM model_provider_benchmarks "
            "WHERE model_provider_id = %s AND configuration->'metadata'->>'purpose' = 'docs-role-screenshots'",
            (model["pair_id"],),
        )
        frozen_at = cursor.fetchone()["frozen_at"]
        cursor.execute(
            "INSERT INTO benchmark_workloads "
            "(id, name, model_id, model_name, provenance, requests, request_count, created_at) "
            "VALUES (%s, %s, %s, %s, %s, %s, 10, COALESCE(%s, now())) "
            "ON CONFLICT(id) DO UPDATE SET name=EXCLUDED.name, "
            "created_at=LEAST(benchmark_workloads.created_at, EXCLUDED.created_at) "
            "RETURNING created_at",
            (
                workload["id"],
                workload["name"],
                model["id"],
                model["name"],
                "synthetic",
                Json(workload["requests"]),
                frozen_at,
            ),
        )
        workload["created_at"] = cursor.fetchone()["created_at"].isoformat()
        cursor.execute(
            "SELECT * FROM model_provider_benchmarks WHERE model_provider_id = %s "
            "AND configuration->'metadata'->>'purpose' = 'docs-role-screenshots' ORDER BY recorded_at, id",
            (model["pair_id"],),
        )
        runs = cursor.fetchall()
        if not runs:
            raise SystemExit("Apply the illustrative benchmark seed first")
        latest_date = runs[-1]["recorded_at"].date()
        latest_runs = [run for run in runs if run["recorded_at"].date() == latest_date]
        reference = latest_runs[0]["id"]
        production = {
            "max_num_seqs": 16,
            "max_num_batched_tokens": 4096,
            "enable_prefix_caching": True,
            "speculative_config": "",
        }
        runtime = {
            "runtime": {
                "devices": {"devices": [{"kind": "nvidia", "name": "Documentation GPU", "memory_total_mb": 46080}]}
            }
        }
        # The same workload spans two context limits in the documentation timeline.
        recent = {**production, "max_model_len": 24576}
        earlier = {**production, "max_model_len": 32768}
        series = context(recent, runtime, workload, {})["series_key"]
        earlier_series = context(earlier, runtime, workload, {})["series_key"]
        recheck_id = None
        if os.environ.get("LOGOS_DOCS_LATENCY_RECHECK") == "true":
            recheck_id = next(run["id"] for run in runs if run["configuration"]["nightly"].get("parameters"))
        for run in runs:
            configuration = run["configuration"]
            configuration.update(
                tool="guidellm",
                workload={key: workload[key] for key in ("id", "name", "provenance", "request_count", "created_at")},
            )
            nightly = configuration["nightly"]
            current = run["recorded_at"].date() == latest_date
            nightly.update(
                reference_id=reference if current else runs[0]["id"],
                series_key=series if current else earlier_series,
                workload_id=workload["id"],
                selection_policy=SELECTION_POLICY,
                eligible_for_selection=True,
            )
            configuration["serving"] = {**(recent if current else earlier), **nightly.get("parameters", {})}
            run["sample_size"] = 10
            metrics = run["metrics"]
            rate = (
                metrics.get("aggregate_output_tokens_per_second")
                or metrics["output_tokens_per_second"]["successful"]["mean"]
            )
            metrics["aggregate_output_tokens_per_second"] = rate
            metrics["request_totals"] = {"total": 10, "successful": 10, "errored": 0, "incomplete": 0}
            is_trial = bool(nightly.get("parameters"))
            median, p95 = 800, 1000
            if is_trial:
                median, p95 = (680, 900) if run["id"] == runs[-1]["id"] else (720, 950)
                nightly["selection_source"] = "agent"
            if nightly.pop("p95_recheck", None):
                nightly.pop("selection_issues", None)
            if run["id"] == recheck_id:
                # The original candidate missed the strict p95 gate by 4%. Only its diagnostic repeat passes.
                p95 = 1040
                nightly.update(
                    eligible_for_selection=False,
                    selection_issues=["p95 request latency increased from 1000 to 1040 ms"],
                    p95_recheck={
                        "status": "completed",
                        "baseline_id": nightly["baseline_id"],
                        "candidate_id": run["id"],
                        "workload_id": workload["id"],
                        "original_baseline": {"median_latency_ms": 800, "p95_latency_ms": 1000},
                        "original_candidate": {"median_latency_ms": median, "p95_latency_ms": p95},
                        "repeat_baseline": {"median_latency_ms": 820, "p95_latency_ms": 1050},
                        "repeat_candidate": {"median_latency_ms": 710, "p95_latency_ms": 980},
                        "baseline_median_spread_ms": 20,
                        "baseline_p95_spread_ms": 50,
                        "baseline_median_spread_percent": 2.5,
                        "baseline_p95_spread_percent": 5,
                        "repeat_passed": True,
                        "repeat_issues": [],
                    },
                )
            nightly["length_mismatches"] = int(is_trial)
            metrics["replay_samples"] = [
                {
                    "source_log_id": index,
                    "output_tokens": 130 if is_trial and index == 3 else 100,
                    "finish_reason": "stop",
                    "latency_ms": median if index <= 8 else p95,
                }
                for index in range(1, 11)
            ]
            metrics["request_latency_ms"] = {"successful": {"percentiles": {"p50": median, "p95": p95}}}
            cursor.execute(
                "UPDATE model_provider_benchmarks SET configuration=%s, metrics=%s, sample_size=10, dataset=%s "
                "WHERE id=%s",
                (Json(configuration), Json(metrics), "requests/" + workload["id"], run["id"]),
            )
        best = min(latest_runs, key=median_latency)
        baseline = next(run for run in runs if run["id"] == best["configuration"]["nightly"]["baseline_id"])
        optimizer = {
            "selection_policy": SELECTION_POLICY,
            "best_median_latency_ms": median_latency(best),
            "series_key": series,
            "workload_id": workload["id"],
            "reference_id": reference,
            "best_benchmark_id": best["id"],
            "best_throughput": best["metrics"]["aggregate_output_tokens_per_second"],
            "best_parameters": {"max_num_seqs": 20, "max_num_batched_tokens": 4096},
            "iterations": 3,
            "production_adoption": {
                "benchmark_id": best["id"],
                "baseline_id": best["configuration"]["nightly"]["baseline_id"],
                "throughput": best["metrics"]["aggregate_output_tokens_per_second"],
                "baseline_throughput": 42,
                "selection_policy": SELECTION_POLICY,
                "median_latency_ms": median_latency(best),
                "baseline_median_latency_ms": median_latency(baseline),
                "p95_latency_ms": p95_latency(best),
                "baseline_p95_latency_ms": p95_latency(baseline),
            },
        }
        optimizer["nightly_session"] = {
            "date": latest_date.isoformat(),
            "rounds": len({run["configuration"]["nightly"]["baseline_id"] for run in latest_runs}),
            "successful_configurations": len(latest_runs),
        }
        if best["recorded_at"].date() == latest_date:
            optimizer["nightly_session"]["production_adoption"] = optimizer["production_adoption"]
        cursor.execute(
            "UPDATE nightly_benchmarks SET workload_id=%s, optimizer=%s WHERE model_provider_id=%s",
            (workload["id"], Json(optimizer), model["pair_id"]),
        )
        # Link an earlier measured result so the example proves it does not open the latest run.
        example = runs[len(runs) // 2]
        round_ids = [example["configuration"]["nightly"]["baseline_id"], example["id"]]
        payload = {
            "model_id": model["id"],
            "model_provider_id": model["pair_id"],
            "provider_name": model["provider_name"],
            "status": "interrupted_recovered",
            "successful_configurations": 3,
            "interruption_reason": "The GPU capacity check refused to load the model during restoration.",
            "recovery_resumes": 2,
            "recovery_retry_limit_reached": True,
            **result(runs, [{"benchmark_id": run_id, "status": "success"} for run_id in round_ids]),
        }
        title, body = notification_message(payload)
        event_key = f"docs-benchmark-result:{model['pair_id']}"
        cursor.execute("DELETE FROM notifications WHERE event_key = %s", (event_key,))
        cursor.execute(
            "INSERT INTO notifications(type, title, body, payload, source, event_key) "
            "VALUES ('benchmark_result_ready', %s, %s, %s, 'orchestrator', %s) RETURNING id",
            (title, body, Json(payload), event_key),
        )
        notification_id = cursor.fetchone()["id"]
        cursor.execute(
            "INSERT INTO notification_recipients(notification_id, recipient_kind, recipient_role) "
            "VALUES (%s, 'role', 'logos_admin')",
            (notification_id,),
        )
        window_ended = os.environ.get("LOGOS_DOCS_WINDOW_ENDED") == "true"
        if window_ended or os.environ.get("LOGOS_DOCS_ACTIVE_BENCHMARK") == "true":
            # Status illustration only. These rows do not submit inference tasks.
            recorded_at = (
                datetime.combine(latest_date, time(8, 0, 1), ZoneInfo("Europe/Berlin"))
                if window_ended
                else datetime.now(timezone.utc)
            )
            marker = "docs-performance-status"
            cursor.execute("DELETE FROM jobs WHERE request_payload->>'purpose' = %s", (marker,))
            cursor.execute(
                "INSERT INTO jobs(status, environment, request_payload, result_payload, error_message, "
                "created_at, updated_at) "
                "VALUES (%s, 'model-provider-benchmark', %s, %s, %s, %s, %s)",
                (
                    "failed" if window_ended else "running",
                    Json(
                        {
                            "purpose": marker,
                            "model_provider_id": model["pair_id"],
                            "provider_id": model["provider_id"],
                            "provider_name": model["provider_name"],
                            "model_id": model["id"],
                            "model_name": model["name"],
                            "dataset": "requests/" + workload["id"],
                            "samples": 10,
                            "subset": "main",
                            "split": "test",
                            "max_output_tokens": 512,
                            "batch": {"configurations": [{}, {}], "repetitions": 1},
                        }
                    ),
                    Json(
                        {
                            "stage": "cancelled" if window_ended else "benchmarking",
                            "started_samples": 10,
                            **({"completed_samples": 3} if window_ended else {}),
                            "total_samples": 10,
                            "total_runs": 2,
                            "completed_runs": 0,
                            "run_index": 1,
                        }
                    ),
                    "window_closed_below_half" if window_ended else None,
                    recorded_at,
                    recorded_at,
                ),
            )
        print(json.dumps({"workload": workload["id"], "reference": reference, "illustrative_runs": len(runs)}))
