"""Public serving configuration from current worker telemetry."""

from datetime import datetime, timedelta, timezone

from logos.benchmarks.guidellm_runner import lane_is_serving, lane_serving_configuration
from logos.logosnode_snapshot import _LOGOSNODE_STATS_STALE_AFTER_SECONDS, _parse_iso_datetime


def _reported_lane_settings(lane):
    settings = lane_serving_configuration(lane)
    # The worker flags typed values that raw engine arguments can override.
    # It withholds the raw values, so these controls cannot be confirmed.
    for field in lane.get("nightly_blocked_vllm_fields") or []:
        settings.pop(field, None)
    return settings


def deployment_snapshot(snapshot, model, *, online, series_key=None, maintenance=False, refresh_failed=False):
    """Report serving replicas separately from the availability of comparable settings."""
    snapshot = snapshot or {}
    runtime = snapshot.get("runtime") or {}
    observed = _parse_iso_datetime(runtime.get("timestamp"))
    # Request-count patches reuse the previous lane sample. A heartbeat or a
    # freshly received count patch does not confirm the configuration is current.
    if not online:
        status = "offline"
    elif refresh_failed:
        status = "unreachable"
    elif not observed or observed.tzinfo is None or snapshot.get("first_status_received") is False:
        status = "waiting"
    elif abs(datetime.now(timezone.utc) - observed) > timedelta(seconds=_LOGOSNODE_STATS_STALE_AFTER_SECONDS):
        status = "stale"
    elif not isinstance(runtime.get("lanes"), list):
        status = "waiting"
    else:
        status = None

    lanes = (
        [] if status else [lane for lane in runtime["lanes"] if isinstance(lane, dict) and lane.get("model") == model]
    )
    ready = [lane for lane in lanes if lane_is_serving(lane) and not lane.get("transition")]
    replicas = [
        {"lane_id": lane.get("lane_id"), "configuration": _reported_lane_settings(lane)} for lane in ready or lanes
    ]
    configuration = replicas[0]["configuration"] if replicas else {}
    mixed = any(replica["configuration"] != configuration for replica in replicas[1:])
    states = {lane.get("runtime_state") for lane in lanes}
    lane_state = next(iter(states)) if len(states) == 1 else None
    if status is None:
        if ready:
            status = "active"
        elif not lanes:
            overrides = (runtime.get("configured_vllm_by_model") or {}).get(model)
            if isinstance(overrides, dict):
                configuration = lane_serving_configuration({"lane_config": {"vllm_config": overrides}})
            status = "configured" if configuration or model in snapshot.get("configured_models", []) else "no_lane"
        elif any(lane.get("transition") for lane in lanes):
            status = "transitioning"
        elif all(lane.get("sleep_state") == "sleeping" or lane.get("runtime_state") == "sleeping" for lane in lanes):
            status = "sleeping"
        else:
            status = lane_state if lane_state in {"starting", "stopped", "error", "cold"} else "not_ready"
    return {
        "available": bool(ready),
        "status": status,
        "active_replicas": len(ready),
        "replicas": replicas,
        "mixed_configuration": mixed,
        "observed_at": observed.isoformat() if observed and observed.tzinfo else None,
        "lane_state": ready[0].get("runtime_state") if ready else lane_state,
        "maintenance": maintenance,
        "series_key": series_key if ready and not mixed and not maintenance else None,
        "configuration": configuration if ready and not mixed else {},
        "configured_settings": configuration if not ready and not mixed else {},
    }
