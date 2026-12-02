"""Plan bounded worker blocks from the daily rotation and its persisted claims."""

from hashlib import sha256

from logos.benchmarks.nightly import CAPACITY_RETRY_SECONDS, CAPACITY_WAITING, window_changed_since_last_run
from logos.benchmarks.workloads import canonical

TRIALS_PER_WORKER = 12


def window_session(row, day):
    session = (row.get("optimizer") or {}).get("nightly_session") or {}
    if session.get("date") == str(day) and session.get("window_revision", 0) == row.get("window_revision", 0):
        return session
    return {}


def uses_daily_slot(row, day):
    session = (row.get("optimizer") or {}).get("nightly_session") or {}
    return row["last_run_date"] == day and not session.get("slot_released")


def ready_for_claim(row, now):
    if not row["enabled"] or row.get("recovery"):
        return False
    if row["last_run_date"] != now.date() or window_changed_since_last_run(row):
        return True
    if row.get("status") == CAPACITY_WAITING:
        updated = row.get("updated_at")
        return not updated or (now - updated).total_seconds() >= CAPACITY_RETRY_SECONDS
    return row.get("status") in {"continuing", "running"}


def _waves(pairs, slots):
    """Offer different workers each parallel slot before considering a second model."""
    pending = list(pairs)
    while pending:
        providers = set()
        wave, deferred = [], []
        for pair, provider in pending:
            if len(wave) == slots or provider in providers:
                deferred.append((pair, provider))
            else:
                wave.append((pair, provider))
                providers.add(provider)
        yield wave
        pending = deferred


def worker_blocks(rows, candidates, day, free_slots, parallelism):
    """Keep the original quota winners and finish a started worker's planned models first."""
    plans = {}
    for row in rows:
        session = window_session(row, day)
        if "worker_plan" in session:
            plans[session["worker_id"]] = session["worker_plan"]

    by_pair = {row["model_provider_id"]: row for row in rows}
    pairs = [(pair, provider) for pair, provider in candidates if provider not in plans or pair in plans[provider]]

    def priority(item):
        pair, provider = item
        row = by_pair[pair]
        waiting = (
            row["last_run_date"] == day
            and row.get("status") == CAPACITY_WAITING
            and not window_changed_since_last_run(row)
        )
        resumed = provider in plans and not waiting
        return (waiting, not resumed, not uses_daily_slot(row, day))

    pairs.sort(key=priority)
    admitted = []
    for wave in _waves(pairs, parallelism):
        for pair, provider in wave:
            if not uses_daily_slot(by_pair[pair], day):
                if free_slots <= 0:
                    continue
                free_slots -= 1
            admitted.append((pair, provider))

    # A worker's first claim carries its complete ordered model list. It survives
    # restoration, a new scheduler process and changes in the queue's date order.
    models = {}
    for pair, provider in admitted:
        models.setdefault(provider, []).append(pair)
    for provider, members in models.items():
        plan = plans.get(provider, members[:TRIALS_PER_WORKER])
        eligible_models = [pair for pair in plan if pair in members]
        if eligible_models:
            yield provider, plan, eligible_models


def trial_allocation(plan, pair):
    quotient, remainder = divmod(TRIALS_PER_WORKER, len(plan))
    return quotient + (plan.index(pair) < remainder)


def trial_start_key(config, lane):
    """Identify the starting lane settings for candidate tracking on the default dataset."""
    identity = [config, lane.get("nightly_engine_fingerprint"), lane.get("nightly_vllm_version")]
    return sha256(canonical(identity).encode()).hexdigest()


def submitted_parameters(session, key):
    history = session.get("default_dataset_trials") or {}
    return list(history.get("parameters", [])) if history.get("start_key") == key else []
