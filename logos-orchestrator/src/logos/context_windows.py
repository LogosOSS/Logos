"""Context windows for deployment selection and model listings."""

import logging
import time
from collections.abc import Callable, Iterator

from logos.context_budget import required_context_tokens
from logos.dbutils.dbmanager import DBManager, derived_reported_context_length
from logos.dbutils.types import Deployment, normalize_provider_type
from logos.logosnode_registry import LogosNodeRuntimeRegistry
from logos.logosnode_snapshot import _lane_served_context_window

logger = logging.getLogger("LogosLogger")

_CONTEXT_TTL_SECONDS = 10.0
_context_cache: dict[str, tuple[float, dict]] = {}


def _cached_context(db_factory: Callable[[], DBManager], source: str, read: Callable[[DBManager], dict]) -> dict:
    """Cache each successful database lookup separately so a failed source can recover on the next request."""
    now = time.monotonic()
    cached = _context_cache.get(source)
    if cached is not None and now - cached[0] < _CONTEXT_TTL_SECONDS:
        return cached[1]
    try:
        with db_factory() as db:
            contexts = read(db)
    except Exception:
        logger.warning("Failed to load the %s by model", source, exc_info=True)
        return {}
    _context_cache[source] = (now, contexts)
    return contexts


def _worker_contexts(registry: LogosNodeRuntimeRegistry) -> Iterator[tuple[int, dict, list | None]]:
    try:
        provider_ids = registry.active_provider_ids()
    except Exception:
        return
    for provider_id in provider_ids:
        snapshot = registry.peek_runtime_snapshot(provider_id)
        runtime = (snapshot or {}).get("runtime")
        if not isinstance(runtime, dict):
            continue
        profiles = runtime.get("model_profiles")
        if not isinstance(profiles, dict):
            profiles = {}
        lanes = runtime.get("lanes")
        yield provider_id, profiles, lanes if isinstance(lanes, list) else None


def _lane_windows(lanes: list, profiles: dict) -> Iterator[tuple[str, int]]:
    for lane in lanes:
        if isinstance(lane, dict) and lane.get("model"):
            yield lane["model"], _lane_served_context_window(lane, profiles)


def _provider_windows(registry: LogosNodeRuntimeRegistry) -> dict[tuple[int, str], int]:
    """Take the narrowest known lane per worker and use the profile ceiling for models without a lane."""
    windows: dict[tuple[int, str], int] = {}
    for provider_id, profiles, lanes in _worker_contexts(registry):
        if lanes is None:
            continue
        models_with_lanes = set()
        for model, window in _lane_windows(lanes, profiles):
            models_with_lanes.add(model)
            if window > 0:
                key = (int(provider_id), model)
                windows[key] = min(windows.get(key, window), window)
        for model, profile in profiles.items():
            if model in models_with_lanes:
                continue
            ceiling = derived_reported_context_length(profile)
            if ceiling > 0:
                windows[int(provider_id), model] = ceiling
    return windows


def prefer_deployments_with_context_room(
    deployments: list[Deployment], payload: dict, model_names: dict[int, str], registry: LogosNodeRuntimeRegistry
) -> list[Deployment]:
    """Keep unknown and fitting windows. If all workers for a model are too narrow, keep the widest."""
    required = required_context_tokens(payload)
    if required is None:
        return deployments
    windows = _provider_windows(registry)
    if not windows:
        return deployments

    candidates = []
    widest_by_model: dict[int, int] = {}
    for deployment in deployments:
        model_id = int(deployment["model_id"])
        model = model_names.get(model_id)
        # An unknown window remains a candidate for the full request.
        window = required
        if model and normalize_provider_type(deployment.get("type")) == "logosnode":
            window = windows.get((int(deployment["provider_id"]), model), required)
        candidates.append((deployment, model_id, window))
        widest_by_model[model_id] = max(widest_by_model.get(model_id, window), window)

    rescued = 0
    for model_id, widest in widest_by_model.items():
        if widest < required:
            rescued += 1
            logger.warning(
                "Context routing: request needs ~%d tokens but the widest served window for "
                "model %s is %d — keeping the widest lane so the engine can answer",
                required,
                model_names.get(model_id, str(model_id)),
                widest,
            )

    fitting = [
        deployment for deployment, model_id, window in candidates if window >= min(required, widest_by_model[model_id])
    ]
    if len(fitting) != len(deployments):
        logger.info(
            "Context routing: request needs ~%d tokens; %d of %d deployment(s) serve a wide enough window%s",
            required,
            len(fitting),
            len(deployments),
            f" (+{rescued} widest lane(s) of fully-filtered model(s) kept)" if rescued else "",
        )
    return fitting or deployments


def served_context_window_stats(
    registry: LogosNodeRuntimeRegistry, db_factory: Callable[[], DBManager]
) -> dict[str, dict[str, int]]:
    """Combine current lane and cloud windows with profile ceilings, historic maxima and catalog fallbacks."""
    stats: dict[str, dict[str, int]] = {}

    def record(model: str, field: str, value: int) -> None:
        entry = stats.setdefault(model, {})
        combine = min if field == "current_min" else max
        entry[field] = combine(entry.get(field, value), value)

    for _, profiles, lanes in _worker_contexts(registry):
        for model, profile in profiles.items():
            ceiling = derived_reported_context_length(profile)
            if ceiling > 0:
                record(model, "overall", ceiling)
        for model, window in _lane_windows(lanes or [], profiles):
            if window > 0:
                record(model, "current_min", window)
                record(model, "current_max", window)

    cloud = _cached_context(db_factory, "cloud context windows", lambda db: db.get_cloud_context_by_model())
    for model, entry in cloud.items():
        current_min = entry.get("current_min")
        current_max = entry.get("current_max") or current_min
        overall = entry.get("overall") or current_max
        if current_min:
            record(model, "current_min", current_min)
        if current_max:
            record(model, "current_max", current_max)
        if overall:
            record(model, "overall", overall)

    historic = _cached_context(db_factory, "historic max context", lambda db: db.get_historic_max_context_by_model())
    for model, value in historic.items():
        entry = stats.setdefault(model, {})
        if value > entry.get("overall", 0):
            entry["overall"] = value

    catalog = _cached_context(db_factory, "catalog context windows", lambda db: db.get_catalog_context_by_model())
    for model, value in catalog.items():
        if model not in stats:
            stats[model] = {"current_min": value, "current_max": value, "overall": value}
    return stats


def model_context_fields(entry: dict[str, int] | None) -> dict[str, int]:
    """Publish known windows on OpenAI model objects, including the vLLM alias for the smallest served window."""
    if not entry:
        return {}
    fields = {"max_model_len": entry["current_min"]} if entry.get("current_min") else {}
    for key in ("current_min", "current_max", "overall"):
        if entry.get(key):
            fields[f"max_model_len_{key}"] = entry[key]
    return fields
