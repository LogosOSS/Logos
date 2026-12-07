"""Read-only preview of the next nightly rotation, using scheduler eligibility."""

from datetime import timedelta

from logos.benchmarks.nightly import CAPACITY_WAITING, MAX_PAIRS_PER_NIGHT, window_changed_since_last_run
from logos.benchmarks.nightly_rotation import uses_daily_slot, worker_blocks
from logos.maintenance_window import MaintenanceWindow, maintenance_node_limit


def overview(schedules, scheduler, now, *, recovery_pending=False, claimed_count=None):
    """Preview candidates, not reservations: readiness may change before admission."""
    window = MaintenanceWindow.current()
    today = now.date()
    tomorrow = today + timedelta(days=1)
    claimed = claimed_count if claimed_count is not None else sum(uses_daily_slot(row, today) for row in schedules)
    blocked = recovery_pending or any(row.get("recovery") for row in schedules)
    continuing_today = False
    result = []
    providers = {}
    _, end = window.bounds(now)
    for row in schedules:
        rescheduled = row["last_run_date"] == today and window_changed_since_last_run(row)
        continuing = row["last_run_date"] == today and (
            rescheduled or row.get("status") in {"continuing", "running", CAPACITY_WAITING}
        )
        has_place = claimed < MAX_PAIRS_PER_NIGHT or (continuing and uses_daily_slot(row, today))
        continuing_today |= row["enabled"] and continuing and has_place and now < end
        next_day = tomorrow if now >= end or not has_place else today
        state, reason = "disabled", "Nightly runs are disabled"
        recent = row["last_run_date"] is not None and 0 <= (today - row["last_run_date"]).days <= 7
        success = recent and any(item.get("status") == "success" for item in row.get("report", []))
        if success and row["enabled"]:
            state, reason = "recent", "Successful benchmark within the last 7 days"
        if row.get("recovery"):
            state, reason = "blocked", "Worker recovery is pending"
            if row.get("status") in {"running", "preparing"}:
                state, reason = "busy", "Benchmark model is reserved for testing or restoration"
        elif row["enabled"]:
            if row.get("provider_id") is not None:
                providers[row["model_provider_id"]] = row["provider_id"]
            if blocked:
                state, reason = "blocked", "Automatic benchmarks wait for the reserved worker"
            elif row["last_run_date"] == next_day and not rescheduled and row.get("status") == CAPACITY_WAITING:
                state, reason = "waiting", "Waiting for enough free memory for the benchmark"
            elif row["last_run_date"] == next_day and not rescheduled:
                state, reason = (
                    ("next", "Another optimization round in this window; production configuration confirmed")
                    if row.get("status") in {"continuing", "running"}
                    else (
                        ("recent", "Already tested in this window")
                        if success
                        else ("waiting", "Already attempted in this window")
                    )
                )
            else:
                try:
                    target, _, _ = scheduler.target_lane(row["model_provider_id"], disable_missing=False)
                    providers[row["model_provider_id"]] = target["provider_id"]
                    state, reason = (
                        ("next", "The updated benchmark window can run today")
                        if rescheduled and next_day == today
                        else ("queued", "Later in the automatic benchmarks rotation")
                    )
                except RuntimeError as exc:
                    state, reason = "blocked", str(exc)
        result.append(
            {
                "model_id": row["model_id"],
                "model_provider_id": row["model_provider_id"],
                "provider_name": row["provider_name"],
                "state": state,
                "reason": reason,
                "last_run_date": row["last_run_date"],
                "recent_success": success,
                "next_date": next_day if row["enabled"] else None,
            }
        )
    for day, remaining in ((today, MAX_PAIRS_PER_NIGHT - claimed), (tomorrow, MAX_PAIRS_PER_NIGHT)):
        if day == tomorrow and claimed >= MAX_PAIRS_PER_NIGHT and continuing_today:
            continue
        pending = {
            item["model_provider_id"]: item
            for item in result
            if item["state"] in {"queued", "next"}
            and item["next_date"] == day
            and item["model_provider_id"] in providers
        }
        pairs = [(pair, providers[pair]) for pair in pending]
        for _, _, models in worker_blocks(schedules, pairs, day, remaining, maintenance_node_limit()):
            for pair in models:
                if pending[pair]["state"] == "queued":
                    pending[pair]["state"] = "next"
                    pending[pair][
                        "reason"
                    ] = "Candidate for the next window; subject to worker availability and calibration"
    fallback_day = tomorrow if now >= window.bounds(now)[1] or claimed >= MAX_PAIRS_PER_NIGHT else today
    next_day = min((item["next_date"] for item in result if item["next_date"]), default=fallback_day)
    return {"schedules": result, "next_date": next_day, "window": window.describe()}
