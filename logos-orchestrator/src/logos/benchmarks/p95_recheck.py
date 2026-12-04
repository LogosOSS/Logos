"""One diagnostic baseline/candidate replay pair on the reserved lane."""

import asyncio

from logos.benchmarks import nightly_store as store
from logos.benchmarks import optimization
from logos.benchmarks.guidellm_runner import apply_serving_overrides
from logos.benchmarks.nightly import NIGHTLY_JOB_KIND, P95_RECHECK_RESULT, NightlyStopped
from logos.dbutils.dbmanager import DBManager


def _timings(run):
    return {"median_latency_ms": optimization.median_latency(run), "p95_latency_ms": optimization.p95_latency(run)}


def can_repeat(search, recovery, trial_limit, remaining_seconds, measurement_seconds):
    identity_known = search.get("baseline_key") or (search.get("worker_session") and search.get("recheck_devices"))
    return bool(
        identity_known
        and not recovery.get("p95_recheck_for")
        and not recovery.get("adoption")
        and trial_limit - len(recovery.get("trial_jobs", [])) >= 2
        and 0 < 3 * measurement_seconds < remaining_seconds
    )


async def _measure(scheduler, pair_id, role, settings, recovery, evidence):
    capture = {}
    kind_token = NIGHTLY_JOB_KIND.set(f"p95_recheck_{role}")
    result_token = P95_RECHECK_RESULT.set(capture)
    try:
        job_id, task = await scheduler.submit(pair_id, settings)
    finally:
        P95_RECHECK_RESULT.reset(result_token)
        NIGHTLY_JOB_KIND.reset(kind_token)
    try:
        recovery["last_job_id"] = job_id
        recovery.setdefault("trial_jobs", []).append(job_id)
        evidence[f"repeat_{role}"] = {"job_id": job_id}
        store.save_p95_recheck(pair_id, evidence)
        await task
    finally:
        if not task.done():
            task.cancel()
            await asyncio.gather(task, return_exceptions=True)
        if task.cancelled():
            # A task cancelled before its first event-loop turn cannot finalize its own pending job.
            with DBManager() as db:
                db.cancel_model_benchmark_job(job_id, "Diagnostic measurement cancelled")
    return job_id, capture


def _matches_original(repeat, original, workload_id):
    if not repeat:
        return False
    config, prior = repeat["configuration"], original["configuration"]
    workload = config.get("workload") or {}
    return (
        workload.get("id") == workload_id
        and workload.get("coding_checks") == prior.get("workload", {}).get("coding_checks")
        and repeat["sample_size"] == original["sample_size"]
        and bool(config.get("serving"))
        and config["serving"] == prior.get("serving")
    )


async def repeat(
    scheduler,
    pair_id,
    baseline,
    candidate,
    settings,
    baseline_settings,
    search,
    recovery,
    report,
    expected_vllm,
    measurement_seconds,
):
    """Replay A then B. Reserve one observed measurement duration for restoring the worker."""
    evidence = {
        "status": "started",
        "baseline_id": baseline["id"],
        "candidate_id": candidate["id"],
        "workload_id": search["workload_id"],
        "original_baseline": _timings(baseline),
        "original_candidate": _timings(candidate),
        "repeat_passed": None,
    }
    recovery["p95_recheck_for"] = candidate["id"]
    # Worker lifecycle commands may finish after a local timeout. Queue a confirmed restore behind them on recovery.
    recovery["p95_recheck_in_flight"] = True
    store.save(pair_id, "running", report, recovery)
    store.save_p95_recheck(pair_id, evidence)

    async def verify_environment():
        scheduler._require_lease()
        scheduler._check_window(pair_id)
        if not await scheduler._same_measurement_environment(
            pair_id, search, baseline_settings, recovery, expected_vllm, recheck=True
        ):
            search["baseline_id"] = None
            raise NightlyStopped("interrupted_recovered")

    repeats = []
    try:
        duration = min(3 * measurement_seconds, scheduler._remaining_seconds() - measurement_seconds)
        async with asyncio.timeout(duration):
            for role, original, config in (
                ("baseline", baseline, baseline_settings),
                ("candidate", candidate, settings),
            ):
                if scheduler.calibration and scheduler.calibration.benchmarks_must_wait():
                    evidence["reason"] = "Calibration is waiting"
                    return False
                if scheduler._remaining_seconds() <= measurement_seconds * (3 if role == "baseline" else 2):
                    evidence["reason"] = "Insufficient time to finish and restore the worker"
                    return False
                if not scheduler.healthy(recovery["provider_id"]):
                    raise RuntimeError("Worker is no longer healthy")
                if role == "baseline":
                    # Empty overrides keep the live configuration. Restore A before measuring A again.
                    await verify_environment()
                    await scheduler._restore_lane(recovery)
                    expected_vllm = recovery["vllm_config"]
                await verify_environment()
                job_id, capture = await _measure(scheduler, pair_id, role, config, recovery, evidence)
                expected_vllm = apply_serving_overrides(recovery["vllm_config"], config.serving_overrides)
                await verify_environment()
                if not _matches_original(capture, original, search["workload_id"]):
                    evidence["reason"] = "No complete repeat with the original workload and serving settings"
                    return False
                capture["id"] = job_id
                capture["configuration"]["nightly"] = {
                    "baseline_id": repeats[0]["id"] if repeats else job_id,
                    "series_key": search["series_key"],
                    "selection_policy": optimization.SELECTION_POLICY,
                }
                repeats.append(capture)
                observed = _timings(capture)
                evidence[f"repeat_{role}"].update(observed)
                if None in observed.values():
                    evidence["reason"] = "Repeat latency unavailable"
                    return False
                if role == "baseline":
                    if issues := optimization.eligibility_issues(capture, capture):
                        evidence["reason"] = "Repeated baseline did not pass its checks"
                        evidence["repeat_issues"] = issues
                        return False
                    for percentile in ("median", "p95"):
                        key = f"{percentile}_latency_ms"
                        first = evidence["original_baseline"][key]
                        spread = abs(observed[key] - first)
                        evidence[f"baseline_{percentile}_spread_ms"] = spread
                        evidence[f"baseline_{percentile}_spread_percent"] = spread / first * 100
                    store.save_p95_recheck(pair_id, evidence)
        evidence["repeat_issues"] = optimization.eligibility_issues(repeats[1], repeats[0])
        evidence["repeat_passed"] = not evidence["repeat_issues"]
        evidence["status"] = "completed"
        recovery.pop("p95_recheck_in_flight")
        return True
    except TimeoutError:
        evidence["reason"] = "Diagnostic time budget expired"
        return False
    except (RuntimeError, asyncio.CancelledError) as exc:
        evidence["reason"] = exc.reason if isinstance(exc, NightlyStopped) else "Diagnostic measurement interrupted"
        raise
    finally:
        if evidence["status"] != "completed":
            evidence["status"] = "partial"
        store.save_p95_recheck(pair_id, evidence)
