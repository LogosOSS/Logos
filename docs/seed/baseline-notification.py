"""Optional role-guide example. Run after request-workload-example.py in the isolated documentation stack."""

import os
from copy import deepcopy
from datetime import datetime, time, timedelta
from zoneinfo import ZoneInfo

import psycopg2
from psycopg2.extras import Json, RealDictCursor

# Each round starts with a baseline. The last round varies three settings independently.
BASELINE_MEDIAN_MS = 39906.5
BASELINE_P95_MS = 70821.9
TRIALS = [
    [{"max_num_seqs": n} for n in (17, 18, 19, 20)],
    [{"max_num_batched_tokens": n} for n in (2304, 2560, 2816, 3072)],
    [{"max_num_seqs": 20}, {"max_num_batched_tokens": 3072}, {"enable_prefix_caching": False}],
]


def seed(cursor):
    cursor.execute(
        "SELECT b.*, mp.model_id, p.name AS provider_name FROM model_provider_benchmarks b "
        "JOIN model_provider mp ON mp.id = b.model_provider_id JOIN providers p ON p.id = mp.provider_id "
        "WHERE p.name = 'Docs Local Worker' AND b.configuration->'metadata'->>'purpose' = 'docs-role-screenshots' "
        "AND b.configuration->'nightly'->>'selection_policy' = 'end_to_end_latency_v1' "
        "AND b.id = (b.configuration->'nightly'->>'baseline_id')::integer ORDER BY b.recorded_at, b.id LIMIT 1"
    )
    sample = cursor.fetchone()
    if not sample:
        raise SystemExit("Apply the role seed and request-workload-example.py first")
    event = f"docs-baseline-notification:{sample['model_provider_id']}"
    cursor.execute("SELECT pg_advisory_xact_lock(hashtext(%s))", (event,))
    cursor.execute(
        "SELECT b.id FROM notifications n JOIN model_provider_benchmarks b "
        "ON b.id=(n.payload->>'benchmark_id')::integer WHERE n.event_key=%s AND b.model_provider_id=%s "
        "AND b.configuration->'metadata'->>'purpose'='docs-baseline-notification'",
        (event, sample["model_provider_id"]),
    )
    if existing := cursor.fetchone():
        return existing["id"]
    cursor.execute("DELETE FROM notifications WHERE event_key=%s", (event,))

    count = sum(1 + len(trials) for trials in TRIALS)
    cursor.execute(
        "SELECT nextval(pg_get_serial_sequence('model_provider_benchmarks','id')) AS id FROM generate_series(1,%s)",
        (count,),
    )
    ids = (row["id"] for row in cursor.fetchall())
    berlin = ZoneInfo("Europe/Berlin")
    date = sample["recorded_at"].astimezone(berlin).date() + timedelta(days=1)
    start = datetime.combine(date, time(5), berlin)
    reference = None
    for trials in TRIALS:
        for variant, parameters in enumerate([{}, *trials]):
            run_id = next(ids)
            if not variant:
                baseline = run_id
                reference = reference or run_id
            config, metrics = deepcopy(sample["configuration"]), deepcopy(sample["metrics"])
            median, p95 = BASELINE_MEDIAN_MS + 765.4 * variant, BASELINE_P95_MS
            metrics["request_latency_ms"] = {"successful": {"percentiles": {"p50": median, "p95": p95}}}
            for i, request in enumerate(metrics["replay_samples"]):
                request["latency_ms"] = median if i < 8 else p95
            end = start + timedelta(minutes=4)
            config["metadata"]["purpose"] = "docs-baseline-notification"
            config["measurement"] = {"started_at": start.isoformat(), "ended_at": end.isoformat()}
            config["nightly"].update(
                baseline_id=baseline,
                reference_id=reference,
                parameters=parameters,
                original={key: config["serving"][key] for key in parameters},
                selection_source="agent" if variant else "baseline",
                eligible_for_selection=not variant,
                selection_issues=["Median request latency did not improve"] if variant else [],
            )
            config["serving"].update(parameters)
            cursor.execute(
                "INSERT INTO model_provider_benchmarks "
                "(id, model_provider_id, dataset, sample_size, configuration, metrics, recorded_at) "
                "VALUES (%s,%s,%s,%s,%s,%s,%s)",
                (
                    run_id,
                    sample["model_provider_id"],
                    sample["dataset"],
                    sample["sample_size"],
                    Json(config),
                    Json(metrics),
                    end,
                ),
            )
            start += timedelta(minutes=6)

    # Stored notifications from this format do not contain a per-round trial count.
    payload = {key: sample[key] for key in ("model_provider_id", "model_id", "provider_name")}
    payload.update(
        status="completed",
        date=date.isoformat(),
        rounds=len(TRIALS),
        successful_configurations=count,
        production_adoption=None,
        benchmark_id=baseline,
        baseline_id=baseline,
        reference_id=reference,
        selection_policy="end_to_end_latency_v1",
        changes=[],
        median_latency_ms=BASELINE_MEDIAN_MS,
        p95_latency_ms=BASELINE_P95_MS,
        baseline_median_latency_ms=BASELINE_MEDIAN_MS,
        baseline_p95_latency_ms=BASELINE_P95_MS,
    )
    body = (
        f"{sample['provider_name']} · {count} successful configurations\n"
        "Benchmark completed.\nProduction settings restored.\n"
        f"Benchmark #{baseline}. Median {BASELINE_MEDIAN_MS:g} → {BASELINE_MEDIAN_MS:g} ms, "
        f"p95 {BASELINE_P95_MS:g} → {BASELINE_P95_MS:g} ms (baseline → result). No parameter changes."
    )
    cursor.execute(
        "INSERT INTO notifications(type, title, body, payload, source, event_key) "
        "VALUES ('benchmark_result_ready','Nightly benchmark finished',%s,%s,'orchestrator',%s) RETURNING id",
        (body, Json(payload), event),
    )
    cursor.execute(
        "INSERT INTO notification_recipients(notification_id, recipient_kind, recipient_role) "
        "VALUES (%s, 'role', 'logos_admin')",
        (cursor.fetchone()["id"],),
    )
    return baseline


if os.environ.get("LOGOS_DOCS_ENABLED") != "true":
    raise SystemExit("Run only in the isolated documentation orchestrator")
with psycopg2.connect(os.environ["LOGOS_DB_URL"]) as db, db.cursor(cursor_factory=RealDictCursor) as cursor:
    print(f"Role-guide notification links to round baseline #{seed(cursor)}")
