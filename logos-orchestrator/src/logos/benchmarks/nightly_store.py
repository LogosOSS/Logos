"""Persistent nightly opt-in, date claims and recovery journal."""

import json
from contextlib import contextmanager

from sqlalchemy import text

from logos.benchmarks import optimization
from logos.benchmarks.configuration import SPECULATIVE_LABELS, canonical_speculative_config
from logos.benchmarks.nightly import (
    CAPACITY_WAITING,
    MAX_PAIRS_PER_NIGHT,
    P95_RECHECK_JOBS,
    window_changed_since_last_run,
)
from logos.benchmarks.nightly_rotation import submitted_parameters, trial_allocation
from logos.dbutils.dbmanager import DBManager, _init_engine
from logos.maintenance_window import MaintenanceWindow, maintenance_node_limit

LOCK_ID = 125500301
MAX_RECOVERY_RESUMES = 2
UNCHANGED = object()


@contextmanager
def cluster_lock(*, shared=False):
    """Hold a dedicated session lock through execution and restoration."""
    acquire = "pg_try_advisory_lock_shared" if shared else "pg_try_advisory_lock"
    release = "pg_advisory_unlock_shared" if shared else "pg_advisory_unlock"
    with _init_engine().connect() as connection:
        acquired = connection.execute(text(f"SELECT {acquire}(:key)"), {"key": LOCK_ID}).scalar()
        connection.commit()
        try:
            yield connection if acquired else None
        finally:
            if acquired:
                try:
                    connection.execute(text(f"SELECT {release}(:key)"), {"key": LOCK_ID})
                    connection.commit()
                except Exception:
                    connection.invalidate()
                    raise


def rows() -> list[dict]:
    with DBManager() as db:
        return [
            dict(row)
            for row in db.session.execute(
                text(
                    "SELECT * FROM nightly_benchmarks ORDER BY last_run_date NULLS FIRST, "
                    "CASE WHEN status IN ('continuing', :capacity_waiting) THEN updated_at END NULLS FIRST, "
                    "model_provider_id"
                ),
                {"capacity_waiting": CAPACITY_WAITING},
            ).mappings()
        ]


def overview_rows() -> list[dict]:
    """Return public schedule metadata in the scheduler's rotation order."""
    with DBManager() as db:
        return [
            dict(row)
            for row in db.session.execute(
                text(
                    "SELECT n.*, mp.model_id, mp.provider_id, p.name AS provider_name FROM nightly_benchmarks n "
                    "JOIN model_provider mp ON mp.id = n.model_provider_id "
                    "JOIN providers p ON p.id = mp.provider_id "
                    "ORDER BY n.last_run_date NULLS FIRST, n.model_provider_id"
                )
            ).mappings()
        ]


def status(pair_id: int) -> dict:
    with DBManager() as db:
        row = (
            db.session.execute(
                text(
                    "SELECT model_provider_id, enabled, last_run_date, status, report, workload_id, optimizer, "
                    "window_revision, last_run_window_revision, "
                    "recovery IS NOT NULL AS recovery_required FROM nightly_benchmarks WHERE model_provider_id = :id"
                ),
                {"id": pair_id},
            )
            .mappings()
            .first()
        )
        return (
            dict(row)
            if row
            else {
                "model_provider_id": pair_id,
                "enabled": False,
                "status": "disabled",
                "report": [],
                "recovery_required": False,
                "workload_id": None,
                "optimizer": {},
            }
        )


def active_trial(pair_id: int, provider_id: int, job_id: int, worker_session: str) -> dict | None:
    """Read the requested changes for an active job in its current Nightly reservation."""
    with DBManager() as db:
        row = (
            db.session.execute(
                text(
                    "SELECT n.report, n.recovery->'vllm_config' AS original, "
                    "n.recovery->'search'->'baseline_id' AS baseline_id, "
                    "j.request_payload->'serving_overrides' AS overrides "
                    "FROM nightly_benchmarks n JOIN jobs j ON j.id = :job "
                    "WHERE n.model_provider_id = :pair_id AND n.enabled AND n.status = 'running' "
                    "AND n.recovery->>'provider_id' = :provider_id "
                    "AND j.environment = 'model-provider-benchmark' AND j.status IN ('pending', 'running') "
                    "AND j.request_payload->>'nightly' = 'true' "
                    "AND j.request_payload->>'model_provider_id' = :pair "
                    "AND j.request_payload->>'provider_id' = :provider_id "
                    "AND j.request_payload->>'provider_session_id' = :worker_session "
                    "AND COALESCE(j.request_payload->>'recovery_fenced', 'false') <> 'true'"
                ),
                {
                    "job": job_id,
                    "pair_id": pair_id,
                    "pair": str(pair_id),
                    "provider_id": str(provider_id),
                    "worker_session": worker_session,
                },
            )
            .mappings()
            .first()
        )
    if not row:
        return None
    baseline_id = row["baseline_id"] or optimization.round_baseline_id(row["report"])
    changes = _active_trial_changes(row["original"], row["overrides"]) if baseline_id else []
    return {"baseline_id": baseline_id, "changes": changes}


def _active_trial_changes(original: dict | None, overrides: dict | None) -> list[dict]:
    from logos.benchmarks.guidellm_runner import lane_serving_configuration

    original = original or {}
    captured = lane_serving_configuration({"lane_config": {"vllm_config": original}})
    # Only the known Nightly variation controls belong in this response.
    # The journal and request can also contain arbitrary worker arguments.
    changes = []
    for key in (
        "max_num_seqs",
        "max_num_batched_tokens",
        "kv_cache_dtype",
        "enable_prefix_caching",
        "speculative_config",
    ):
        after = (overrides or {}).get(key)
        if after is None:
            continue
        before = _trial_value(key, captured.get(key))
        after = _trial_value(key, after)
        if after not in (None, "Custom") and before != after:
            changes.append({"parameter": key, "before": before, "after": after})
    return changes


def _trial_value(key: str, value: int | str | bool | None) -> int | str | bool | None:
    if key == "max_num_seqs" and (value is None or type(value) is int and value == 0):
        return "Auto"
    if key in ("max_num_seqs", "max_num_batched_tokens"):
        return value if type(value) is int and value > 0 else None
    if key == "kv_cache_dtype":
        if value in (None, "", "auto"):
            return "Auto"
        return "fp8" if value in ("fp8", "fp8_e4m3") else "Custom"
    if key == "enable_prefix_caching":
        return value if type(value) is bool else None
    return SPECULATIVE_LABELS.get(canonical_speculative_config(value), "Custom")


def set_window(window: MaintenanceWindow, expected: MaintenanceWindow) -> bool:
    """Compare and set the shared window and reopen date claims only after a real edit."""
    default = MaintenanceWindow.from_env()
    with DBManager() as db:
        changed = db.session.execute(
            text(
                "UPDATE maintenance_window SET window_start = :start, window_end = :end WHERE singleton "
                "AND COALESCE(window_start, CAST(:default_start AS time)) = :expected_start "
                "AND COALESCE(window_end, CAST(:default_end AS time)) = :expected_end"
            ),
            {
                "start": window.start,
                "end": window.end,
                "default_start": default.start,
                "default_end": default.end,
                "expected_start": expected.start,
                "expected_end": expected.end,
            },
        ).rowcount
        if changed and expected != window:
            db.session.execute(text("UPDATE nightly_benchmarks SET window_revision = window_revision + 1"))
        db.session.commit()
        return bool(changed)


def set_enabled(pair_id: int, enabled: bool, expected: bool, workload_id=UNCHANGED, expected_workload_id=None) -> dict:
    """Compare-and-set prevents a stale confirmation from toggling newer state."""
    with DBManager() as db:
        db.session.execute(
            text("INSERT INTO nightly_benchmarks(model_provider_id) VALUES (:id) ON CONFLICT DO NOTHING"),
            {"id": pair_id},
        )
        changed = db.session.execute(
            text(
                "UPDATE nightly_benchmarks SET enabled = :enabled, updated_at = CURRENT_TIMESTAMP, "
                "workload_id = CASE WHEN :change_workload THEN :workload_id ELSE workload_id END, "
                "optimizer = CASE WHEN :change_workload AND workload_id IS DISTINCT FROM :workload_id "
                "THEN jsonb_strip_nulls(jsonb_build_object('nightly_session', optimizer->'nightly_session')) "
                "ELSE optimizer END, "
                "status = CASE WHEN recovery IS NOT NULL THEN status "
                "WHEN status IN ('continuing', :capacity_waiting) THEN status "
                "WHEN :enabled THEN 'scheduled' ELSE 'disabled' END "
                "WHERE model_provider_id = :id AND enabled = :expected AND (NOT :enabled OR recovery IS NULL) "
                "AND (NOT :change_workload OR (workload_id IS NOT DISTINCT FROM :expected_workload "
                "AND recovery IS NULL AND status NOT IN ('running', 'preparing', 'continuing', 'recovery_required')))"
            ),
            {
                "id": pair_id,
                "enabled": enabled,
                "expected": expected,
                "change_workload": workload_id is not UNCHANGED,
                "workload_id": None if workload_id is UNCHANGED else workload_id,
                "expected_workload": expected_workload_id,
                "capacity_waiting": CAPACITY_WAITING,
            },
        )
        if not changed.rowcount:
            raise ValueError("Nightly state changed or recovery is required. Refresh before confirming.")
        db.session.commit()
    return status(pair_id)


# A pair that has only waited for GPU capacity can yield its daily place.
# Keep the marker through disable/re-enable, scheduler restarts and window edits.
_USES_DAILY_SLOT = "NOT COALESCE((optimizer->'nightly_session'->>'slot_released')::boolean, false)"


def claim(pair_id: int, day, *, window: MaintenanceWindow | None = None, worker_id=None, worker_plan=None) -> bool:
    """Atomically claim the pair and journal its bounded share of the worker's trials."""
    with DBManager() as db:
        if window is not None and MaintenanceWindow.read(db, for_share=True) != window:
            return False
        row = (
            db.session.execute(
                text(
                    "SELECT last_run_date, last_run_window_revision, window_revision, optimizer, status "
                    "FROM nightly_benchmarks WHERE model_provider_id = :id AND enabled AND recovery IS NULL "
                    "FOR UPDATE"
                ),
                {"id": pair_id},
            )
            .mappings()
            .first()
        )
        if row is None:
            return False
        same_day = row["last_run_date"] == day
        revision = row["window_revision"]
        optimizer = row["optimizer"] or {}
        session = optimizer.get("nightly_session") or {}
        same_window = same_day and row["last_run_window_revision"] == revision
        resumable = row["status"] in {"continuing", CAPACITY_WAITING}
        # Only the cluster lease owner can restart a claim orphaned before its first journal write.
        if worker_plan and row["status"] == "running":
            resumable = True
        if same_window and not resumable:
            return False
        if row["last_run_date"] and row["last_run_date"] > day:
            return False
        slot_owned = same_day and not session.get("slot_released")
        if not slot_owned and _claimed_today(db, day) >= MAX_PAIRS_PER_NIGHT:
            return False
        new_session = session.get("date") != str(day) or session.get("window_revision", 0) != revision
        if new_session:
            optimizer.pop("last_round_result", None)
            session = {
                "date": str(day),
                "window_revision": revision,
                "rounds": 0,
                "trials_used": 0,
                "successful_configurations": 0,
                "slot_from_previous_window": bool(slot_owned and not same_window),
            }
        if worker_plan and "trial_budget" not in session:
            session.update(
                worker_id=worker_id, worker_plan=worker_plan, trial_budget=trial_allocation(worker_plan, pair_id)
            )
        session["slot_released"] = False
        optimizer["nightly_session"] = session
        db.session.execute(
            text(
                "UPDATE nightly_benchmarks SET last_run_date = :day, last_run_window_revision = window_revision, "
                "status = 'running', report = '[]'::jsonb, "
                "optimizer = CAST(:optimizer AS jsonb) "
                "WHERE model_provider_id = :id"
            ),
            {"id": pair_id, "day": day, "optimizer": json.dumps(optimizer)},
        )
        db.session.commit()
        return True


def bind_workload(pair_id, workload_id):
    """Bind the admitted night's inputs without discarding its previous search parameters."""
    with DBManager() as db:
        changed = db.session.execute(
            text(
                "UPDATE nightly_benchmarks SET workload_id = :workload WHERE model_provider_id = :id "
                "AND enabled AND status IN ('running', 'preparing')"
            ),
            {"id": pair_id, "workload": workload_id},
        )
        if not changed.rowcount:
            raise ValueError("The nightly schedule is no longer available for source selection")
        db.session.commit()


def _claimed_today(db, day) -> int:
    return db.session.execute(
        text(f"SELECT COUNT(*) FROM nightly_benchmarks WHERE last_run_date = :day AND {_USES_DAILY_SLOT}"), {"day": day}
    ).scalar_one()


def claimed_today(day) -> int:
    with DBManager() as db:
        return _claimed_today(db, day)


def _enqueue_completion_event(db, event_id: str, payload: dict) -> None:
    db.session.execute(
        text(
            "INSERT INTO benchmark_completion_events(event_id, payload) "
            "VALUES (:event, CAST(:payload AS jsonb)) ON CONFLICT (event_id) DO NOTHING"
        ),
        {"event": event_id, "payload": json.dumps(payload)},
    )


def save(
    pair_id: int, state: str, report: list, recovery: dict | None, *, adoption_failure: dict | None = None
) -> None:
    with DBManager() as db:
        db.session.execute(
            text(
                "UPDATE nightly_benchmarks SET status = :state, report = CAST(:report AS jsonb), "
                "recovery = CAST(:recovery AS jsonb), updated_at = CURRENT_TIMESTAMP WHERE model_provider_id = :id"
            ),
            {
                "id": pair_id,
                "state": state,
                "report": json.dumps(report),
                "recovery": json.dumps(recovery) if recovery is not None else None,
            },
        )

        if adoption_failure is not None:
            target = (
                db.session.execute(
                    text(
                        "SELECT mp.model_id, p.name AS provider_name FROM model_provider mp "
                        "JOIN providers p ON p.id = mp.provider_id WHERE mp.id = :id"
                    ),
                    {"id": pair_id},
                )
                .mappings()
                .first()
            )
            if target is not None:
                _enqueue_completion_event(
                    db,
                    f"nightly-adoption-failed:{pair_id}:{adoption_failure['benchmark_id']}",
                    {**adoption_failure, **target, "model_provider_id": pair_id},
                )
        db.session.commit()


def has_active_benchmarks(excluding: list[int] | None = None) -> bool:
    with DBManager() as db:
        return bool(
            db.session.execute(
                text(
                    "SELECT EXISTS(SELECT 1 FROM jobs WHERE environment = 'model-provider-benchmark' "
                    "AND status IN ('pending', 'running') AND NOT (id = ANY(CAST(:excluded AS integer[])))) "
                    "OR EXISTS(SELECT 1 FROM maintenance_benchmark)"
                ),
                {"excluded": excluding or []},
            ).scalar()
        )


def manual_admission(db, provider_id: int) -> bool:
    """Serialize admission against nightly execution, including recovery after a crash."""
    acquired = db.session.execute(text("SELECT pg_try_advisory_xact_lock(:key)"), {"key": LOCK_ID}).scalar()
    return (
        bool(acquired)
        and not db.session.execute(
            text(
                "SELECT EXISTS(SELECT 1 FROM nightly_benchmarks WHERE recovery IS NOT NULL) "
                "OR EXISTS(SELECT 1 FROM maintenance_calibration) "
                "OR EXISTS(SELECT 1 FROM maintenance_benchmark WHERE provider_id = :provider OR provider_id IS NULL) "
                "OR EXISTS(SELECT 1 FROM jobs WHERE environment = 'model-provider-benchmark' "
                "AND status IN ('pending', 'running') AND request_payload->>'provider_id' = :provider_text) "
                "OR (SELECT COUNT(*) FROM ("
                "SELECT id FROM jobs WHERE environment = 'model-provider-benchmark' "
                "AND status IN ('pending', 'running') UNION SELECT job_id FROM maintenance_benchmark"
                ") AS active_jobs) >= :limit"
            ),
            {"limit": maintenance_node_limit(), "provider": provider_id, "provider_text": str(provider_id)},
        ).scalar()
    )


def lock_held(connection) -> bool:
    """A reconnected SQL session must not continue under a lost advisory lock."""
    if connection.invalidated or connection.closed:
        return False
    try:
        held = connection.execute(
            text(
                "SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype = 'advisory' "
                "AND pid = pg_backend_pid() AND classid = 0 AND objid = :key AND granted)"
            ),
            {"key": LOCK_ID},
        ).scalar()
        connection.commit()
        return bool(held)
    except Exception:
        return False


def write_progress(job_id: int, completed: int, total: int) -> None:
    with DBManager() as db:
        db.session.execute(
            text(
                "UPDATE jobs SET result_payload = COALESCE(result_payload, '{}'::jsonb) || CAST(:progress AS jsonb) "
                "WHERE id = :id AND status = 'running'"
            ),
            {"id": job_id, "progress": json.dumps({"completed_samples": completed, "total_samples": total})},
        )

        db.session.commit()


def disable_missing_target(pair_id: int) -> None:
    with DBManager() as db:
        db.session.execute(
            text("UPDATE nightly_benchmarks SET enabled = false WHERE model_provider_id = :id"), {"id": pair_id}
        )
        db.session.commit()


def has_recovery():
    with DBManager() as db:
        return bool(
            db.session.execute(
                text("SELECT EXISTS(SELECT 1 FROM nightly_benchmarks WHERE recovery IS NOT NULL)")
            ).scalar()
        )


def calibration_claims():
    with DBManager() as db:
        return [
            dict(row)
            for row in db.session.execute(
                # The age by the database clock, the one created_at was set by.
                text(
                    "SELECT *, EXTRACT(EPOCH FROM now() - created_at) AS age_s "
                    "FROM maintenance_calibration ORDER BY provider_id"
                )
            ).mappings()
        ]


def maintenance_holders():
    """Calibration claims, maintenance benchmarks and nightly recoveries, with names for display."""
    with DBManager() as db:
        calibrations = db.session.execute(
            text(
                "SELECT c.*, EXTRACT(EPOCH FROM now() - c.created_at) AS age_s, p.name AS provider_name "
                "FROM maintenance_calibration c LEFT JOIN providers p ON p.id = c.provider_id ORDER BY c.provider_id"
            )
        ).mappings()
        calibrations = [dict(row) for row in calibrations]
        # The same jobs and claims has_active_benchmarks counts. A claimed job
        # that already ended keeps its metadata while its cleanup runs.
        benchmarks = db.session.execute(
            text(
                "SELECT COALESCE(j.id, b.job_id) AS job_id, j.status, "
                "COALESCE(b.created_at, j.created_at) AS since, "
                "EXTRACT(EPOCH FROM now() - COALESCE(b.created_at, j.created_at)) AS age_s, "
                "COALESCE(b.provider_id, (j.request_payload->>'provider_id')::integer) AS provider_id, "
                "COALESCE(p.name, j.request_payload->>'provider_name') AS provider_name, "
                "j.request_payload->>'model_name' AS model_name, "
                "COALESCE(j.request_payload->>'nightly', 'false') = 'true' AS nightly "
                "FROM (SELECT * FROM jobs WHERE environment = 'model-provider-benchmark' "
                "AND (status IN ('pending', 'running') OR id IN (SELECT job_id FROM maintenance_benchmark))) AS j "
                "FULL OUTER JOIN maintenance_benchmark AS b ON b.job_id = j.id "
                "LEFT JOIN providers p ON p.id = COALESCE(b.provider_id, (j.request_payload->>'provider_id')::integer) "
                "ORDER BY since, job_id"
            )
        ).mappings()
        benchmarks = [dict(row) for row in benchmarks]
        recoveries = db.session.execute(
            text(
                "SELECT n.model_provider_id, n.status, n.updated_at AS since, "
                "EXTRACT(EPOCH FROM now() - n.updated_at) AS age_s, "
                "COALESCE(mp.provider_id, (n.recovery->>'provider_id')::integer) AS provider_id, "
                "p.name AS provider_name, COALESCE(m.name, n.recovery->>'model') AS model_name "
                "FROM nightly_benchmarks n LEFT JOIN model_provider mp ON mp.id = n.model_provider_id "
                "LEFT JOIN providers p ON p.id = mp.provider_id LEFT JOIN models m ON m.id = mp.model_id "
                "WHERE n.recovery IS NOT NULL ORDER BY n.model_provider_id"
            )
        ).mappings()
        recoveries = [dict(row) for row in recoveries]
    return {"calibrations": calibrations, "benchmarks": benchmarks, "recoveries": recoveries}


def claim_calibration(provider_id, token, automatic=False) -> bool:
    with DBManager() as db:
        claimed = db.session.execute(
            text(
                "INSERT INTO maintenance_calibration (provider_id, token, automatic) VALUES (:pid, :token, :automatic) "
                "ON CONFLICT (provider_id) DO NOTHING RETURNING provider_id"
            ),
            {"pid": provider_id, "token": token, "automatic": automatic},
        ).scalar_one_or_none()
        db.session.commit()
        return claimed is not None


def confirm_calibration(token):
    with DBManager() as db:
        db.session.execute(
            text("UPDATE maintenance_calibration SET confirmed = true WHERE token = :token"), {"token": token}
        )
        db.session.commit()


def release_calibration(token):
    with DBManager() as db:
        db.session.execute(text("DELETE FROM maintenance_calibration WHERE token = :token"), {"token": token})
        db.session.commit()


def claim_benchmark(db, job_id, provider_id):
    db.session.execute(
        text("INSERT INTO maintenance_benchmark (job_id, provider_id) VALUES (:job, :provider)"),
        {"job": job_id, "provider": provider_id},
    )
    db.session.commit()


def release_benchmark(job_id):
    with DBManager() as db:
        db.session.execute(text("DELETE FROM maintenance_benchmark WHERE job_id = :job"), {"job": job_id})
        db.session.commit()


@contextmanager
def execution_lock(pair_id: int):
    """Hold a separate execution lease until the nightly task has finished cleanup."""
    with _init_engine().connect() as connection:
        acquired = connection.execute(
            text("SELECT pg_try_advisory_lock(:namespace, :pair)"), {"namespace": LOCK_ID, "pair": pair_id}
        ).scalar()
        connection.commit()
        try:
            yield connection if acquired else None
        finally:
            if acquired:
                try:
                    connection.execute(
                        text("SELECT pg_advisory_unlock(:namespace, :pair)"),
                        {"namespace": LOCK_ID, "pair": pair_id},
                    )
                    connection.commit()
                except Exception:
                    connection.invalidate()
                    raise


def execution_lock_held(connection, pair_id: int) -> bool:
    if connection.invalidated or connection.closed:
        return False
    try:
        held = connection.execute(
            text(
                "SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype = 'advisory' "
                "AND pid = pg_backend_pid() AND classid = :namespace AND objid = :pair AND objsubid = 2 AND granted)"
            ),
            {"namespace": LOCK_ID, "pair": pair_id},
        ).scalar()
        connection.commit()
        return bool(held)
    except Exception:
        return False


def journal_job(db, pair_id, job_id, kind):
    """Record the dispatch in the transaction that creates the job, including its trial debit."""
    changed = db.session.execute(
        text(
            "UPDATE nightly_benchmarks SET recovery = jsonb_set(CASE WHEN :debit "
            "THEN jsonb_set(recovery, '{trial_jobs}', COALESCE(recovery->'trial_jobs', '[]'::jsonb) "
            "|| to_jsonb(CAST(:job AS integer))) ELSE recovery END, '{last_job_id}', to_jsonb(CAST(:job AS integer))) "
            "WHERE model_provider_id = :pair AND enabled AND recovery IS NOT NULL AND status = 'running' "
            "AND window_revision = last_run_window_revision"
        ),
        {"pair": pair_id, "job": job_id, "debit": kind == "trial" or kind in P95_RECHECK_JOBS},
    ).rowcount
    if not changed:
        raise RuntimeError("The scheduled benchmark no longer owns its maintenance window")
    db.session.commit()


def recovery_jobs(pair_id: int) -> list[int]:
    """Only jobs explicitly owned by this nightly schedule are recovery candidates."""
    with DBManager() as db:
        return list(
            db.session.execute(
                text(
                    "SELECT id FROM jobs WHERE environment = 'model-provider-benchmark' "
                    "AND status IN ('pending', 'running') AND request_payload->>'nightly' = 'true' "
                    "AND request_payload->>'model_provider_id' = :pair"
                ),
                {"pair": str(pair_id)},
            ).scalars()
        )


def fence_recovery_jobs(job_ids: list[int]) -> None:
    """Stop old runners and queued inference from admitting further worker requests."""
    with DBManager() as db:
        db.session.execute(
            text(
                "UPDATE jobs SET request_payload = request_payload || jsonb_build_object('recovery_fenced', true) "
                "WHERE id = ANY(CAST(:ids AS integer[]))"
            ),
            {"ids": job_ids},
        )
        db.session.commit()


def benchmark_requests_allowed(job_id: int) -> bool:
    with DBManager() as db:
        return bool(
            db.session.execute(
                text(
                    "SELECT EXISTS(SELECT 1 FROM jobs WHERE id = :id AND status = 'running' "
                    "AND COALESCE(request_payload->>'recovery_fenced', 'false') <> 'true')"
                ),
                {"id": job_id},
            ).scalar()
        )


def finish_recovery_jobs(job_ids: list[int]) -> None:
    with DBManager() as db:
        db.session.execute(
            text(
                "UPDATE jobs SET status = 'failed', error_message = 'Nightly execution interrupted; worker drained', "
                "updated_at = CURRENT_TIMESTAMP WHERE id = ANY(CAST(:ids AS integer[])) "
                "AND request_payload->>'recovery_fenced' = 'true'"
            ),
            {"ids": job_ids},
        )
        db.session.commit()


def record_comparison(
    benchmark_id, baseline_id, parameters, original, search=None, *, selection_source=None, confirms_benchmark_id=None
):
    """Attach an explicit same-night baseline; never infer a comparison from dates."""
    with DBManager() as db:
        db.session.execute(
            text(
                "UPDATE model_provider_benchmarks SET configuration = configuration || CAST(:comparison AS jsonb) "
                "WHERE id = :id"
            ),
            {
                "id": benchmark_id,
                "comparison": json.dumps(
                    {
                        "nightly": {
                            "selection_policy": optimization.SELECTION_POLICY,
                            "baseline_id": baseline_id,
                            "parameters": parameters,
                            "original": {key: original.get(key) for key in parameters},
                            **(
                                {
                                    "baseline_key": search["baseline_key"],
                                    "measurement_seconds": search["measurement_seconds"],
                                }
                                if search and search.get("baseline_key") and selection_source == "baseline"
                                else {}
                            ),
                            **({"selection_source": selection_source} if selection_source else {}),
                            **({"confirms_benchmark_id": confirms_benchmark_id} if confirms_benchmark_id else {}),
                            **(
                                {
                                    "reference_id": search["reference_id"],
                                    "series_key": search["series_key"],
                                    "workload_id": search["workload_id"],
                                    "source_selection": search.get("source_selection"),
                                }
                                if search
                                else {}
                            ),
                        }
                    }
                ),
            },
        )
        db.session.commit()


def save_p95_recheck(pair_id, evidence):
    """Update only the rejected candidate's diagnostic evidence, preserving its selection and measurement."""
    with DBManager() as db:
        db.session.execute(
            text(
                "UPDATE model_provider_benchmarks SET configuration = jsonb_set(configuration, "
                "'{nightly,p95_recheck}', CAST(:evidence AS jsonb)) "
                "WHERE model_provider_id = :pair AND id = :candidate "
                "AND COALESCE(configuration#>>'{nightly,p95_recheck,status}', 'started') = 'started'"
            ),
            {"pair": pair_id, "candidate": evidence["candidate_id"], "evidence": json.dumps(evidence)},
        )
        db.session.commit()


def round_measurements(pair_id, ids):
    """Read stored metrics only for the deployment whose schedule owns these IDs."""
    if not ids:
        return []
    with DBManager() as db:
        return list(
            db.session.execute(
                text(
                    "SELECT id, configuration, metrics, sample_size FROM model_provider_benchmarks "
                    "WHERE model_provider_id = :pair AND id = ANY(:ids)"
                ),
                {"pair": pair_id, "ids": ids},
            ).mappings()
        )


def adoption_candidate(pair_id, search, report):
    """Read successful measurements for the reserved deployment before adoption."""
    ids = [item["benchmark_id"] for item in report if item.get("status") == "success" and item.get("benchmark_id")]
    if baseline_id := optimization.round_baseline_id(report):
        ids.append(baseline_id)
    return optimization.adoption_candidate(search, round_measurements(pair_id, ids), report)


def selection_summary(pair_id, workload_id=None, *, length_comparison_id=None):
    """Return bounded comparison diagnostics without request or response content."""
    return selection_summaries([pair_id], workload_id, length_comparison_id=length_comparison_id)[pair_id]


def selection_summaries(pair_ids, workload_id=None, *, length_comparison_id=None):
    """The comparison diagnostics of several pairs from one query, newest 100 runs of each."""
    ids = list(dict.fromkeys(pair_ids))
    runs_by_pair = {pair_id: [] for pair_id in ids}
    if ids:
        with DBManager() as db:
            rows = db.session.execute(
                text(
                    "SELECT model_provider_id, id, configuration, metrics, sample_size FROM ("
                    "SELECT model_provider_id, id, configuration, metrics, sample_size, "
                    "ROW_NUMBER() OVER (PARTITION BY model_provider_id ORDER BY id DESC) AS recency "
                    "FROM model_provider_benchmarks WHERE model_provider_id = ANY(:pairs)) ranked "
                    "WHERE recency <= 100 ORDER BY model_provider_id, id DESC"
                ),
                {"pairs": ids},
            ).mappings()
            for row in rows:
                runs_by_pair[row["model_provider_id"]].append(dict(row))
    return {pair_id: _summarize(runs, workload_id, length_comparison_id) for pair_id, runs in runs_by_pair.items()}


def _comparison(run, baseline, *, include_lengths=False):
    nightly = run["configuration"].get("nightly") or {}
    policy = nightly.get("selection_policy")
    issues, length_mismatches, length_changes = (
        optimization.comparison_diagnostics(
            run, baseline, include_length_changes=include_lengths, legacy=policy is None
        )
        if baseline
        else (["No comparison baseline was recorded"], 0, [])
    )
    if policy not in (None, optimization.SELECTION_POLICY):
        issues = ["Unknown selection policy"]
    elif policy is None or baseline is None:
        # A recorded decision survives policy upgrades and its baseline leaving the bounded history.
        if isinstance(nightly.get("selection_issues"), list):
            issues = nightly["selection_issues"]
        elif nightly.get("eligible_for_selection") is True:
            issues = []
        if nightly.get("eligible_for_selection") is False and not issues:
            issues = ["Excluded under the recorded selection policy"]
        if baseline is None:
            length_mismatches = nightly.get("length_mismatches", 0)
    comparison = {
        "benchmark_id": run["id"],
        "baseline_id": nightly.get("baseline_id"),
        "selection_policy": policy,
        "throughput": optimization.rate(run),
        "median_latency_ms": optimization.median_latency(run),
        "p95_latency_ms": optimization.p95_latency(run),
        "baseline_median_latency_ms": optimization.median_latency(baseline) if baseline else None,
        "baseline_p95_latency_ms": optimization.p95_latency(baseline) if baseline else None,
        "issues": issues,
        "length_mismatches": length_mismatches,
    }
    if include_lengths:
        comparison["length_changes"] = length_changes
    return comparison


def _summarize(runs, workload_id, length_comparison_id):
    by_id = {run["id"]: run for run in runs}
    if not workload_id and runs:
        workload_id = runs[0]["configuration"].get("workload", {}).get("id")
    comparisons = []
    for run in runs:
        if not workload_id or run["configuration"].get("workload", {}).get("id") != workload_id:
            continue
        nightly = run["configuration"].get("nightly") or {}
        baseline = by_id.get(nightly.get("baseline_id"))
        comparisons.append(_comparison(run, baseline, include_lengths=run["id"] == length_comparison_id))
    current = [row for row in comparisons if row["selection_policy"] == optimization.SELECTION_POLICY]
    if current:
        observed = sorted(
            (
                row
                for row in current
                if row["median_latency_ms"] is not None and optimization.complete(by_id[row["benchmark_id"]])
            ),
            key=lambda row: (row["median_latency_ms"], row["benchmark_id"]),
        )
    else:
        observed = sorted(
            (row for row in comparisons if row["selection_policy"] is None and row["throughput"] is not None),
            key=lambda row: row["throughput"],
            reverse=True,
        )
    return {
        "best_observed": next(iter(observed), None),
        "best_eligible": next((row for row in observed if not row["issues"]), None),
        "comparisons": comparisons,
    }


def _remember_default_trials(db, session, key, report, trial_jobs):
    submitted = {
        item["job_id"]: item["parameters"]
        for item in report
        if item.get("kind") == "trial" and item.get("job_id") and item.get("parameters")
    }
    # A worker may have accepted the job before the scheduler journaled its outcome.
    missing = trial_jobs - submitted.keys()
    if missing:
        for job, overrides in db.session.execute(
            text("SELECT id, request_payload->'serving_overrides' FROM jobs WHERE id = ANY(:jobs)"),
            {"jobs": list(missing)},
        ):
            if isinstance(overrides, dict):
                submitted[job] = {k: v for k, v in overrides.items() if k in optimization.VARIED_KEYS and v is not None}
    parameters = submitted_parameters(session, key)
    for trial in submitted.values():
        if trial and trial not in parameters:
            parameters.append(trial)
    session["default_dataset_trials"] = {"start_key": key, "parameters": parameters}


def finish(pair_id, state, report, search=None, *, resume_after_recovery=False, next_round_recovery=None):
    """Commit one round with either a retained lane journal or the terminal restoration."""
    from logos.benchmarks.completion import result

    with DBManager() as db:
        row = (
            db.session.execute(
                text(
                    "SELECT n.last_run_date, n.last_run_window_revision, n.status, n.optimizer, n.enabled, n.recovery, "
                    "mp.model_id, p.name AS provider_name "
                    "FROM nightly_benchmarks n "
                    "JOIN model_provider mp ON mp.id = n.model_provider_id JOIN providers p ON p.id = mp.provider_id "
                    "WHERE n.model_provider_id = :id FOR UPDATE OF n"
                ),
                {"id": pair_id},
            )
            .mappings()
            .one()
        )
        previous = row["optimizer"] or {}
        session = dict(previous.get("nightly_session") or {})
        revision = row["last_run_window_revision"]
        same_session = (
            session.get("date") == str(row["last_run_date"]) and session.get("window_revision", 0) == revision
        )
        if not same_session:
            session = {
                "date": str(row["last_run_date"]),
                "window_revision": revision,
                "rounds": 0,
                "successful_configurations": 0,
            }
        optimizer = None
        if search:
            measured_ids = {item["benchmark_id"] for item in report if item.get("benchmark_id")}
            ids = set(measured_ids)
            if baseline_id := optimization.round_baseline_id(report):
                ids.add(baseline_id)
            if "baseline_id" in search:
                session["baseline_id"] = search["baseline_id"]
            runs = (
                list(
                    db.session.execute(
                        text(
                            "SELECT id, configuration, metrics, sample_size FROM model_provider_benchmarks "
                            "WHERE model_provider_id = :pair AND id = ANY(:ids)"
                        ),
                        {"pair": pair_id, "ids": list(ids)},
                    ).mappings()
                )
                if ids
                else []
            )
            optimizer = optimization.select_state(search, runs, report)
            optimizer["last_round_result"] = result(runs, report) or (
                previous.get("last_round_result", {}) if same_session else {}
            )
            adopted = next((item for item in report if item.get("status") == "adopted"), None)
            if adopted:
                if not row["enabled"]:
                    raise RuntimeError("Nightly schedule disabled before adoption committed")
                optimizer["production_adoption"] = adopted
                session["production_adoption"] = adopted
            by_id = {run["id"]: run for run in runs}
            for run in runs:
                if run["id"] not in measured_ids:
                    continue
                comparison = dict(run["configuration"].get("nightly") or {})
                details = _comparison(run, by_id.get(comparison.get("baseline_id")))
                comparison["selection_issues"] = details["issues"]
                comparison["length_mismatches"] = details["length_mismatches"]
                comparison["eligible_for_selection"] = not comparison["selection_issues"]
                db.session.execute(
                    text(
                        "UPDATE model_provider_benchmarks SET configuration = "
                        "jsonb_set(configuration, '{nightly}', CAST(:nightly AS jsonb)) WHERE id = :id"
                    ),
                    {"id": run["id"], "nightly": json.dumps(comparison)},
                )
        if row["last_run_date"] is not None and row["status"] in {"running", "preparing", "recovery_required"}:
            if optimizer is None:
                optimizer = dict(previous)
                if not same_session:
                    optimizer.pop("last_round_result", None)
            if candidate_id := (row["recovery"] or {}).get("p95_recheck_for"):
                session["p95_recheck_for"] = candidate_id
                # A process killed between dispatch and completion leaves the last durable arm visible.
                db.session.execute(
                    text(
                        "UPDATE model_provider_benchmarks SET configuration = jsonb_set(configuration, "
                        "'{nightly,p95_recheck}', (configuration#>'{nightly,p95_recheck}') "
                        "|| CAST(:interruption AS jsonb)) WHERE model_provider_id = :pair AND id = :candidate "
                        "AND configuration#>>'{nightly,p95_recheck,status}' = 'started'"
                    ),
                    {
                        "pair": pair_id,
                        "candidate": candidate_id,
                        "interruption": json.dumps(
                            {"status": "partial", "reason": "Diagnostic measurement interrupted"}
                        ),
                    },
                )
            trial_jobs = set((row["recovery"] or {}).get("trial_jobs", []))
            trial_jobs.update(item["job_id"] for item in report if item.get("kind") == "trial" and item.get("job_id"))
            session["trials_used"] = session.get("trials_used", 0) + len(trial_jobs)
            if not search and trial_jobs and (key := (row["recovery"] or {}).get("trial_start_key")):
                _remember_default_trials(db, session, key, report, trial_jobs)
            dispatched = bool((row["recovery"] or {}).get("last_job_id") or trial_jobs) or any(
                item.get("job_id") or item.get("benchmark_id") for item in report
            )
            if (
                state == CAPACITY_WAITING
                and not session["rounds"]
                and not session.get("slot_from_previous_window")
                and not dispatched
            ):
                session["slot_released"] = True
            successful = sum(item.get("status") == "success" for item in report)
            # Old journals only recorded the round outcome and can lack individual job IDs.
            if dispatched or ("worker_plan" not in session and (state != CAPACITY_WAITING or successful)):
                session["rounds"] += 1
                session["successful_configurations"] += successful
            optimizer["nightly_session"] = session
        if state.startswith("interrupted") or state == "failed":
            reason = next((item["reason"] for item in reversed(report) if item.get("reason")), None)
            if reason:
                session["interruption_reason"] = reason
            elif state.startswith("interrupted"):
                session["interruption_reason"] = "The previous execution ended before worker restoration was confirmed."
        if state == "interrupted_recovered" and optimizer is not None:
            if resume_after_recovery and row["enabled"]:
                resumes = session.get("recovery_resumes", 0)
                if resumes < MAX_RECOVERY_RESUMES:
                    session["recovery_resumes"] = resumes + 1
                    state = "continuing"
                else:
                    session["recovery_retry_limit_reached"] = True
        db.session.execute(
            text(
                "UPDATE nightly_benchmarks SET status = :state, report = CAST(:report AS jsonb), "
                "recovery = CAST(:recovery AS jsonb), "
                "optimizer = COALESCE(CAST(:optimizer AS jsonb), optimizer), updated_at = CURRENT_TIMESTAMP "
                "WHERE model_provider_id = :id"
            ),
            {
                "id": pair_id,
                "state": state,
                "report": json.dumps([] if next_round_recovery is not None else report),
                "recovery": json.dumps(next_round_recovery) if next_round_recovery is not None else None,
                "optimizer": json.dumps(optimizer) if optimizer is not None else None,
            },
        )
        if (
            next_round_recovery is None
            and row["last_run_date"] is not None
            and state not in {"continuing", CAPACITY_WAITING}
        ):
            event_optimizer = optimizer or row["optimizer"] or {}
            payload = {
                "model_provider_id": pair_id,
                "model_id": row["model_id"],
                "provider_name": row["provider_name"],
                "date": str(row["last_run_date"]),
                "status": state,
                "successful_configurations": event_optimizer.get("nightly_session", {}).get(
                    "successful_configurations", sum(item.get("status") == "success" for item in report)
                ),
                "rounds": event_optimizer.get("nightly_session", {}).get("rounds", 1),
                "reference_id": event_optimizer.get("reference_id"),
                "best_benchmark_id": event_optimizer.get("best_benchmark_id"),
                "production_adoption": session.get("production_adoption"),
                "interruption_reason": session.get("interruption_reason"),
                "recovery_resumes": session.get("recovery_resumes", 0),
                "recovery_retry_limit_reached": session.get("recovery_retry_limit_reached", False),
                "benchmark_id": None,
                **event_optimizer.get("last_round_result", {}),
            }
            event_id = f"nightly:{pair_id}:{row['last_run_date']}"
            # Keep the original identity for claims made before window revisions existed.
            if revision:
                event_id += f":{revision}"
            _enqueue_completion_event(db, event_id, payload)
        db.session.commit()


def finalize_continuations(now):
    """Publish the final result only after all restored rounds end, including after a restart."""
    with cluster_lock() as connection:
        if connection is None:
            return
        end = MaintenanceWindow.current().bounds(now)[1]
        for row in rows():
            if row["status"] not in {"continuing", "running", CAPACITY_WAITING} or row["recovery"] is not None:
                continue
            if (
                not row["enabled"]
                or row["last_run_date"] != now.date()
                or window_changed_since_last_run(row)
                or now >= end
            ):
                if not row["enabled"]:
                    state = "disabled"
                elif row["status"] == "running":
                    # The cluster lease is free and the pair never journaled a worker mutation.
                    state = "interrupted_recovered"
                    row["report"].append({"status": state, "reason": "Scheduler stopped before worker preparation."})
                else:
                    state = "capacity_deferred" if row["status"] == CAPACITY_WAITING else "completed"
                finish(row["model_provider_id"], state, row["report"])


async def deliver_completion_events():
    """Queue persisted events for the application server; it deduplicates each event key."""
    from logos.benchmarks.completion import notification_message
    from logos.notifications import enqueue_notification

    with DBManager() as db:
        events = list(
            db.session.execute(
                text(
                    "SELECT event_id, payload FROM benchmark_completion_events WHERE delivered_at IS NULL "
                    "ORDER BY created_at LIMIT 20"
                )
            ).mappings()
        )
    for event in events:
        payload = event["payload"]
        title, body = notification_message(payload)
        queued = enqueue_notification(
            "benchmark_result_ready",
            title,
            body,
            payload,
            [{"kind": "role", "role": "logos_admin"}],
            event_key=event["event_id"],
        )
        if queued:
            with DBManager() as db:
                db.session.execute(
                    text(
                        "UPDATE benchmark_completion_events SET delivered_at = CURRENT_TIMESTAMP "
                        "WHERE event_id = :event"
                    ),
                    {"event": event["event_id"]},
                )
                db.session.commit()
