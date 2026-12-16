"""Secret-gated /internal/* endpoints, called by the Spring webservice."""

import asyncio
import datetime
import hmac
import json
import logging
import secrets
import time
from dataclasses import asdict
from typing import Any, Dict, List

from fastapi import APIRouter, HTTPException, Request
from fastapi.encoders import jsonable_encoder
from fastapi.responses import JSONResponse, StreamingResponse

import logos.main as _main
from logos.agent_credential import issue_agent_credential
from logos.auth import AuthContext
from logos.batch_credential import issue_batch_credential
from logos.benchmarks import nightly_store
from logos.benchmarks.batch_runner import run_benchmark_batch
from logos.benchmarks.configuration import BenchmarkRunSettings
from logos.benchmarks.guidellm_runner import (
    BENCHMARK_JOB_HEADER,
    benchmark_affinity_headers,
    credential_transport_is_secure,
    extract_serving_configuration,
    internal_benchmark_target,
    resolve_benchmark_target,
    run_benchmark_job,
)
from logos.benchmarks.huggingface_datasets import dataset_metadata, search_datasets
from logos.benchmarks.nightly import (
    NIGHTLY_BASELINE_CONFIG,
    NIGHTLY_CONTEXT,
    NIGHTLY_JOB_KIND,
    PROGRESS,
    NightlyCapacityDeferred,
    NightlyStopped,
    RunProgress,
    can_start,
    local_now,
    supervise,
)
from logos.benchmarks.progress import observe_response
from logos.benchmarks.reservations import benchmark_reservations
from logos.benchmarks.worker_limits import validate_worker_overrides, worker_limits
from logos.billing import provider_spend
from logos.calibrated_context import parse_vllm_cache_bytes
from logos.capacity.capacity_planner import RestoreRecordError
from logos.client_tags import cancel as cancel_client_tag
from logos.dbutils.dbmanager import DBManager
from logos.dbutils.dbmodules import JobStatus
from logos.dbutils.dbrequest import (
    BenchmarkLimitsRequest,
    CancelClientTagRequest,
    DatasetMetadataRequest,
    DatasetSearchRequest,
    HfReachabilityRequest,
    InternalAddLaneRequest,
    InternalBenchmarkRequest,
    InternalCalibrateRequest,
    InternalDeleteLaneRequest,
    InternalDrainLaneRequest,
    InternalLaneLoadStatusRequest,
    InternalNodeConfigInsightsRequest,
    InternalNodeConfigReplaceRequest,
    InternalNodeConfigRequest,
    InternalNodeSettingsReplaceRequest,
    InternalReleaseCalibrationClaimRequest,
    InternalReleaseRecoveryRequest,
    InternalRestartLaneRequest,
    InternalRetryCalibrationRequest,
    InternalSleepLaneRequest,
    InternalStopCalibrationRequest,
    InternalWakeLaneRequest,
    LaneLockChangedRequest,
    ModelDeletedRequest,
    RefreshPipelineRequest,
    ReleaseNodeMaintenanceRequest,
)
from logos.dbutils.types import Deployment
from logos.errors import admin_error_response
from logos.hf_license import fetch_hf_license
from logos.hf_reachability import check_hf_reachability
from logos.logosnode_registry import LogosNodeCommandError, LogosNodeOfflineError, MaintenanceBusyError
from logos.logosnode_snapshot import _logosnode_snapshot_is_connected
from logos.main import (
    _INTERNAL_SECRET,
    _background_tasks,
    _benchmark_admission_lock,
    _benchmark_provider_affinity,
    _benchmark_sessions_by_job,
    _benchmark_tasks,
    _benchmark_tasks_by_job,
    _cancel_benchmark_job,
    _dispatch_logosnode_command,
    _execute_cancelling_on_disconnect,
    _filter_logosnode_deployments,
    _find_uncalibrated_models_on_provider,
    _forget_benchmark_task,
    _live_streams,
    _normalize_provider_type,
    _resolve_provider_name,
    _served_context_window_stats,
    refresh_pipeline_runtime_state,
)
from logos.model_profile_store import effective_profile
from logos.model_profile_sync import ProfileDeliveryError, profile_sync
from logos.node_config import SYNC_NODE_CONFIG_ACTION, VALIDATE_NODE_CONFIG_ACTION
from logos.node_config_insights import benchmark_view, build_insights
from logos.notifications import resolve_notifications
from logos.request_content import sanitized_payload_for_logging
from logos.routers.logosnode import _load_node_config, _load_node_settings
from logos.routers.logosnode import _push_node_config as push_node_config
from logos.routers.logosnode import clear_unsupported_in_db, save_node_config, save_node_settings

logger = logging.getLogger("LogosLogger")

router = APIRouter()

_HEALTH_STATUS_RANK: Dict[str, int] = {"DOWN": 0, "DEGRADED": 1, "UP": 2}


def _model_deployment_status(
    deployment: Dict[str, Any], provider_id: int, worker_ids: set[int], snapshots: Dict[int, Dict[str, Any]]
) -> str:
    """Serveability of one model deployment for the per-model health breakdown.

    Deployments outside the local provider inventory are cloud — UP whenever
    configured, because Logos does not probe cloud providers (matching the
    overall /health behaviour). Worker-backed
    deployments are UP when the worker is online, the model is calibrated, and
    a lane is loaded/running or sleeping (a wake is fast). A model that only
    needs a cold load, or that lives on a worker reporting an unhealthy node,
    is DEGRADED; a missing/stale worker or missing calibration is DOWN.
    """
    if provider_id not in worker_ids:
        return "UP"
    snapshot = snapshots.get(provider_id)
    if snapshot is None:
        return "DOWN"
    model_name = str(deployment.get("model_name") or "")
    if model_name not in (snapshot.get("capabilities_models") or []):
        return "DOWN"
    runtime = snapshot.get("runtime") if isinstance(snapshot.get("runtime"), dict) else {}
    node_health = runtime.get("node_health")
    if isinstance(node_health, dict) and node_health.get("healthy") is False:
        return "DEGRADED"
    states = {
        str(lane.get("runtime_state") or "").strip()
        for lane in (runtime.get("lanes") or [])
        if isinstance(lane, dict) and str(lane.get("model") or "").strip() == model_name
    }
    if states & {"loaded", "running", "sleeping"}:
        return "UP"
    # No loaded/running/sleeping lane: a full cold load is needed first.
    return "DEGRADED"


@router.get("/internal/model_health", tags=["admin"])
async def internal_model_health(request: Request):
    """Current per-model health, for the Spring webservice.

    Lane state, worker connection state, and node health exist only in the
    orchestrator's worker registry, so the webservice's get_model_health
    endpoint (API-key authenticated, permission filtered) is served from this
    payload. It is secret-gated rather than part of /health because /health is
    public: the full model catalogue must not be readable without a credential.

    Status codes mirror /health — 503 while every local worker is down, whose
    body still carries the breakdown (cloud models may be serveable) — and the
    entries expose only model names and statuses, best across deployments
    (see :func:`_model_deployment_status`).
    """
    _require_internal_secret(request, disabled_detail="Internal model health endpoint disabled")

    local_ok = False
    model_status: Dict[str, str] = {}
    try:
        with DBManager() as db:
            inventory = db.list_local_providers()
            deployments = db.get_all_deployments_with_names()
        worker_ids: set[int] = set()
        snapshots: Dict[int, Dict[str, Any]] = {}
        for provider in inventory:
            provider_id = int(provider.get("provider_id") or 0)
            if provider_id <= 0:
                continue
            worker_ids.add(provider_id)
            snapshot = _main._logosnode_registry.peek_runtime_snapshot(provider_id)
            if not _logosnode_snapshot_is_connected(snapshot):
                continue
            snapshots[provider_id] = snapshot
            if snapshot.get("capabilities_models"):
                local_ok = True
        for deployment in deployments:
            model_name = str(deployment.get("model_name") or "").strip()
            if not model_name:
                continue
            status = _model_deployment_status(
                deployment, int(deployment.get("provider_id") or 0), worker_ids, snapshots
            )
            current = model_status.get(model_name)
            if current is None or _HEALTH_STATUS_RANK[status] > _HEALTH_STATUS_RANK[current]:
                model_status[model_name] = status
    except Exception:
        logger.exception("Model health check failed to evaluate provider state")
        local_ok = False
        model_status = {}

    return JSONResponse(
        status_code=200 if local_ok else 503,
        content={"models": [{"name": name, "status": model_status[name]} for name in sorted(model_status)]},
    )


@router.post("/internal/lane_lock_changed", tags=["admin"])
async def internal_lane_lock_changed(data: LaneLockChangedRequest, request: Request):
    """Apply a committed lane lock change to the planner's in-memory locks.

    The planner serves locks from memory and only re-reads ``lane_locks`` in
    the background, so this push is what makes a lock take effect at once.
    """
    _require_internal_secret(request, disabled_detail="Internal lane lock endpoint disabled")
    if _main._capacity_planner is None:
        raise HTTPException(status_code=503, detail="Capacity planner not initialized")
    if "restore_lanes_json" in data.model_fields_set:
        record = json.loads(data.restore_lanes_json) if data.restore_lanes_json else None
        _main._capacity_planner.apply_lane_lock(
            data.provider_id,
            data.lane_id,
            data.locked,
            data.revision,
            record=record if isinstance(record, dict) else None,
        )
    else:
        _main._capacity_planner.apply_lane_lock(data.provider_id, data.lane_id, data.locked, data.revision)
    return {"status": "ok"}


@router.post("/internal/model_deleted", tags=["admin"])
async def internal_model_deleted(data: ModelDeletedRequest, request: Request):
    """Take a model that left the catalog out of every node's list, and tell the workers.

    Called by the application server after it committed the deletion. The stored configuration and profiles of
    the name go, and each affected worker is sent the shorter list and the emptied profile.
    """
    _require_internal_secret(request, disabled_detail="Internal model deletion endpoint disabled")
    name = data.model_name.strip()
    if not name:
        raise HTTPException(status_code=400, detail="model_name is required")

    def _forget() -> tuple[list[int], dict[int, list[str]]]:
        with DBManager() as db:
            result = db.forget_deleted_model(name)
            db.session.commit()
            return result

    def _forget_restore_records() -> dict[tuple[int, str], dict]:
        with DBManager() as db:
            changed = db.forget_model_restore_records(name)
            db.session.commit()
            return changed

    configured, reset = await asyncio.to_thread(_forget)
    # Saved lanes, the calibration journal and the intended lane set must not bring the model back, also on a
    # worker with no live lane.
    planner = _main._capacity_planner
    if planner is not None:
        # With the restore records held, no writer can store a record it prepared before the deletion.
        async with planner.restore_records_held():
            planner.forget_restore_records(await asyncio.to_thread(_forget_restore_records))
    coordinator = _main._maintenance_coordinator
    if coordinator is not None and getattr(coordinator, "lane_restore", None) is not None:
        await asyncio.to_thread(coordinator.lane_restore.forget_model, name)
    if _main._logosnode_registry is not None:
        _main._logosnode_registry.forget_desired_lanes_of_model(name)
    for provider_id, models in reset.items():
        for model in models:
            profile_sync.write_cache.forget(provider_id, model)
            profile_sync.recorded_calibrations.pop((provider_id, model), None)
        if models:
            await profile_sync.push_profiles(provider_id, models)
    for provider_id in configured:
        await push_node_config(provider_id)
    # Nobody can approve a model that is gone: its open notices are done for every admin.
    for provider_id in sorted(set(configured) | set(reset)):
        await resolve_notifications("trust_remote_code_required", {"model": name, "provider_id": provider_id})
    await resolve_notifications("trust_remote_code_update", {"model": name})
    stopped = await _stop_model_lanes(name)
    logger.info(
        "Model %s left the catalog: configuration of %d node(s) updated, %d lane(s) stopped",
        name,
        len(configured),
        stopped,
    )
    return {"status": "ok", "nodes": configured}


async def _stop_model_lanes(model_name: str) -> int:
    """Unload every lane that serves the model, on every connected worker; returns how many were stopped.

    A worker that takes the shorter configuration does not stop a running lane, which would keep its GPUs. The
    deletion is committed already, so a lane that cannot be stopped is logged and the others go on.
    """
    registry = _main._logosnode_registry
    if registry is None:
        return 0
    stopped = 0
    for provider_id in registry.active_provider_ids():
        snapshot = registry.peek_runtime_snapshot(provider_id)
        lanes = ((snapshot or {}).get("runtime") or {}).get("lanes") or []
        for lane in lanes:
            if not isinstance(lane, dict) or str(lane.get("model") or "").strip() != model_name:
                continue
            lane_id = str(lane.get("lane_id") or "")
            if not lane_id:
                continue
            try:
                result = await _delete_lane(provider_id, lane_id, expected_model=model_name)
            except Exception:  # noqa: BLE001 - the deletion is committed; one lane must not stop the others
                logger.warning(
                    "Lane %s of deleted model %s on worker %s was not stopped",
                    lane_id,
                    model_name,
                    provider_id,
                    exc_info=True,
                )
                continue
            if getattr(result, "status_code", 200) >= 400:
                logger.warning(
                    "Lane %s of deleted model %s on worker %s was not stopped", lane_id, model_name, provider_id
                )
            else:
                stopped += 1
    return stopped


@router.post("/internal/refresh_pipeline", tags=["admin"])
async def internal_refresh_pipeline(data: RefreshPipelineRequest, request: Request):
    _require_internal_secret(request, disabled_detail="Internal refresh endpoint disabled")
    if not _main._pipeline or not _main._logosnode_facade or not _main._azure_facade:
        raise HTTPException(status_code=503, detail="Pipeline not initialized")
    logger.info(
        "Pipeline refresh requested by Spring (rebuildClassifier=%s, syncCloudModels=%s)",
        data.rebuild_classifier,
        data.sync_cloud_models,
    )
    await refresh_pipeline_runtime_state(rebuild_model_classifier=data.rebuild_classifier)
    if data.sync_cloud_models and _main._cloud_model_sync is not None:
        # Scheduled, not awaited: the pass contacts every cloud upstream in
        # turn and the webservice is blocked on this response, so one
        # unreachable provider would stall a provider edit for a full request
        # timeout. The pass refreshes runtime state itself once it finds
        # something, so nothing is lost by returning first.
        _main._cloud_model_sync.request_refresh()
    if data.sync_cloud_models and _main._azure_deployment_sync is not None:
        _main._azure_deployment_sync.request_refresh()
    return {"status": "ok"}


@router.get("/internal/cloud_model_sync_status", tags=["admin"])
async def internal_cloud_model_sync_status(request: Request):
    """Whether a cloud model sync pass is running or queued, for the webservice.

    A manual refresh is answered before its pass has written anything, and the
    pass contacts every cloud upstream in turn — so "trigger accepted" is not
    "done". The admin UI polls this until the pass the refresh requested has
    finished, instead of guessing from unchanged model lists (the first write
    can land at any moment, and a mid-pass snapshot can look stable).
    """
    _require_internal_secret(request, disabled_detail="Internal cloud model sync status endpoint disabled")
    sync = _main._cloud_model_sync
    return {"running": bool(sync is not None and sync.is_busy())}


@router.get("/internal/provider_status", tags=["admin"])
async def internal_provider_status(request: Request):
    """Connection state of every local provider, for the Spring webservice.

    The webservice serves the statistics VRAM payload from persisted snapshots
    only; live connection state (online/offline) exists solely in the
    orchestrator's worker registry, so it is exposed here for enrichment.
    """
    _require_internal_secret(request, disabled_detail="Internal provider status endpoint disabled")

    with DBManager() as db:
        inventory = db.list_local_providers()

    providers = []
    for provider in inventory:
        provider_id = int(provider.get("provider_id") or 0)
        if provider_id <= 0:
            continue
        runtime_snapshot = _main._logosnode_registry.peek_runtime_snapshot(provider_id)
        connected = _logosnode_snapshot_is_connected(runtime_snapshot)
        last_heartbeat = runtime_snapshot.get("last_heartbeat") if runtime_snapshot else None
        if isinstance(last_heartbeat, datetime.datetime):
            last_heartbeat = last_heartbeat.isoformat()
        connected_at = runtime_snapshot.get("connected_at") if runtime_snapshot else None
        if isinstance(connected_at, datetime.datetime):
            connected_at = connected_at.isoformat()
        # Self-reported by the worker — distinct from connected_at, so it
        # reflects worker uptime even across bridge reconnects.
        worker_started_at = (
            (runtime_snapshot.get("runtime") or {}).get("process_started_at") if runtime_snapshot else None
        )
        # The commit the worker's image was built from, as the worker reports it
        # ("unknown" for a build without one, absent from workers that predate it).
        version_checksum = (runtime_snapshot.get("runtime") or {}).get("version_checksum") if runtime_snapshot else None
        providers.append(
            {
                "provider_id": provider_id,
                "name": provider.get("name"),
                "provider_type": provider.get("provider_type"),
                "connected": connected,
                "connection_state": "online" if connected else "offline",
                "last_heartbeat": last_heartbeat if isinstance(last_heartbeat, str) else None,
                "connected_at": connected_at if isinstance(connected_at, str) else None,
                "worker_started_at": worker_started_at if isinstance(worker_started_at, str) else None,
                "worker_version_checksum": version_checksum if isinstance(version_checksum, str) else None,
                "calibrating": _main._logosnode_registry.is_calibrating(provider_id),
            }
        )
    return {"providers": providers}


@router.get("/internal/perf_trace/{request_id}", tags=["admin"])
async def internal_perf_trace(request: Request, request_id: str):
    """Fetch and consume the env-gated perf trace of one request (the benchmark).

    Only available with ``LOGOS_PERF_TRACE`` enabled — then each request's
    phase timings accumulate in memory and are exposed here exactly once
    (take/pop semantics). The benchmark harness reads it to build the
    nanosecond phase report; with tracing disabled the store is empty and
    this endpoint always 404s.
    """
    _require_internal_secret(request, disabled_detail="Perf trace endpoint disabled")
    from logos import perf_trace  # noqa: PLC0415 (keep the hot path import-free)

    trace = perf_trace.take(request_id)
    if trace is None:
        raise HTTPException(status_code=404, detail="No perf trace for request (tracing disabled or already taken)")
    return trace


@router.delete("/internal/perf_trace", tags=["admin"])
async def internal_perf_trace_flush(request: Request):
    """Drop all pending perf traces (benchmark harness cleanup)."""
    _require_internal_secret(request, disabled_detail="Perf trace endpoint disabled")
    from logos import perf_trace  # noqa: PLC0415

    perf_trace.reset()
    return {"status": "ok"}


@router.get("/internal/model_context_windows", tags=["admin"])
async def internal_model_context_windows(request: Request):
    """Served context window per model name, for the Spring webservice.

    The effective window lives only in the worker runtime snapshots held by
    the orchestrator's registry; the webservice enriches its model listings
    (e.g. the AI-tools setup page) from this map.

    ``windows`` keeps its original shape — model name -> smallest currently
    served window — so an older webservice keeps working. ``stats`` adds the
    ``best`` and ``native`` numbers next to it; see
    :func:`_served_context_window_stats`.
    """
    _require_internal_secret(request)

    stats = _served_context_window_stats()
    return {
        "windows": {model: entry["current_min"] for model, entry in stats.items() if "current_min" in entry},
        "stats": stats,
    }


@router.post("/internal/hf_reachability", tags=["admin"])
async def internal_hf_reachability(data: HfReachabilityRequest, request: Request):
    """Whether the central HF_TOKEN can see a Hugging Face repository.

    Provider-independent, so it needs no connected worker. ``status`` is
    ``reachable``, ``rejected`` (with ``reason_code``) or ``unknown`` when the
    Hub could not be asked; an ``unknown`` result is not a verdict to store.
    """
    _require_internal_secret(request)
    result = await check_hf_reachability(data.hf_repo_id)
    return JSONResponse(content=asdict(result))


@router.post("/internal/hf_license", tags=["admin"])
async def internal_hf_license(data: HfReachabilityRequest, request: Request):
    """The license of a Hugging Face model repository, read with the central
    HF_TOKEN: the SPDX expression the model card declares plus the license
    file's text when the repository carries one, and the acceptable-use
    policy file (USE_POLICY.md, POLICY.md, ...) alongside it when the
    repository publishes one.

    Gated repositories are only readable for a token whose account was
    granted access, so call this for a repository the reachability check has
    answered ``reachable`` for. A non-null ``error`` means the license could
    not be determined (not that the model is unlicensed) — the caller leaves
    its row pending and retries later.
    """
    _require_internal_secret(request)
    result = await fetch_hf_license(data.hf_repo_id)
    return JSONResponse(content=asdict(result))


def _require_internal_secret(request: Request, disabled_detail: str = "Internal endpoint disabled") -> None:
    """Authenticate an /internal/* call: the shared secret, no user context.

    Endpoints that historically reported their own name in the 403 (secret
    not configured) pass it through ``disabled_detail`` so the client-visible
    answer is unchanged.
    """
    if not _INTERNAL_SECRET:
        raise HTTPException(status_code=403, detail=disabled_detail)
    auth_header = request.headers.get("authorization", "")
    token = (
        auth_header.removeprefix("Bearer ").strip()
        if auth_header.lower().startswith("bearer ")
        else auth_header.strip()
    )
    if not hmac.compare_digest(token.encode("utf-8"), _INTERNAL_SECRET.encode("utf-8")):
        raise HTTPException(status_code=401, detail="Invalid or missing internal secret")


@router.post("/internal/client_tags/cancel", tags=["admin"])
async def internal_cancel_client_tag(data: CancelClientTagRequest, request: Request):
    """End every in-flight request a proxy marked with this client tag.

    For a caller that has stopped reading its answers without closing its
    connection — the agent runner, when it freezes a session. Each request
    sees an ordinary client disconnect, so its upstream generation is
    aborted and its slot released at once instead of when the answer ends.
    """
    _require_internal_secret(request)
    cancelled = cancel_client_tag(data.tag)
    if cancelled:
        logger.info("Cancelling %d in-flight request(s) for client tag %s", cancelled, data.tag)
    return JSONResponse(content={"cancelled": cancelled})


@router.get("/internal/live_streams", tags=["admin"])
async def internal_live_streams(request: Request):
    """Token counts of the requests streaming right now, for the statistics page.

    A finished request's usage is in the database; one still running is only
    here, in the process the chunks pass through. Without this the request feed
    shows a row with no numbers for the whole minute a long generation takes,
    and then the totals appear at once when it ends.

    Cheap by construction: a dict of the in-flight requests, no database work,
    and the webservice already polls on the cadence it pushes the feed at.
    """
    _require_internal_secret(request)
    return {"streams": _live_streams.snapshot()}


@router.get("/internal/agent_credentials", tags=["admin"])
def internal_agent_credentials(request: Request):
    """Authorize a gateway subrequest with a fresh, local-only agent token."""
    _require_internal_secret(request, disabled_detail="Internal agent credentials disabled")
    with DBManager() as db:
        key_id = db.get_agent_api_key_id()
    if key_id is None:
        raise HTTPException(status_code=403, detail="Internal agent identity is missing or disabled")
    return JSONResponse(
        content={},
        headers={
            "X-Logos-Agent-Token": issue_agent_credential(key_id),
            "Cache-Control": "no-store",
        },
    )


@router.post("/internal/batch_credentials", tags=["admin"])
async def internal_batch_credentials(request: Request):
    """A scoped credential for the batch proxy, in place of the user's key.

    The Spring webservice proxies the UI's batch pages to the Batch API as
    the caller's own key. The user's key is a long-lived secret and the
    internal hop is plain HTTP in the shipped setup, so the webservice names
    the key by id here (its ownership check already ran) and gets back a
    short-lived credential bound to that one key. That credential — not the
    key value — is what travels to the Batch API.
    """
    _require_internal_secret(request, disabled_detail="Internal batch credential endpoint disabled")
    try:
        body = await request.json()
    except (json.JSONDecodeError, ValueError):
        raise HTTPException(status_code=400, detail="Invalid JSON body")
    api_key_id = body.get("api_key_id") if isinstance(body, dict) else None
    if isinstance(api_key_id, bool) or not isinstance(api_key_id, int):
        raise HTTPException(status_code=400, detail="A batch credential needs an integer 'api_key_id'.")
    with DBManager() as db:
        row = db.get_api_key_by_id(api_key_id)
    if row is None:
        raise HTTPException(status_code=404, detail=f"No such active API key: {api_key_id}.")
    credential, expires_in = issue_batch_credential(api_key_id)
    return {"credential": credential, "expires_in": expires_in}


# How often the live-stream SSE connection checks for a changed snapshot. The
# push is event-driven in effect — a token delta bumps the registry's version
# and the very next check sends it — but the check itself is a short poll so
# the endpoint stays a plain generator instead of event plumbing.
_LIVE_STREAMS_SSE_TICK_S = 0.2


@router.get("/internal/live_streams/stream", tags=["admin"])
async def internal_live_streams_stream(request: Request):
    """The live view as an SSE stream: the current snapshot, then one event
    per change.

    The statistics page's token counts used to move at the webservice's poll
    interval; this lets the webservice forward a change the moment it happens
    and push it to its websocket clients in real time. The payload is the
    same shape as ``/internal/live_streams`` so both clients parse one way.
    """
    _require_internal_secret(request)

    async def events():
        version = -1
        while True:
            current = _live_streams.version
            if current != version:
                version = current
                yield f"data: {json.dumps({'streams': _live_streams.snapshot()})}\n\n"
            else:
                # A comment line: keeps idle (but healthy) connections from
                # being reaped by anything in the middle.
                yield ": ping\n\n"
            await asyncio.sleep(_LIVE_STREAMS_SSE_TICK_S)

    return StreamingResponse(
        events(),
        media_type="text/event-stream",
        headers={"Cache-Control": "no-cache", "X-Accel-Buffering": "no"},
    )


@router.get("/internal/calibration_probe_logs", tags=["admin"])
def internal_calibration_probe_logs(model_name: str, request: Request):
    """Every node's most recent calibration probe log for one model.

    Backs the webservice's model-error-report page (Complete Logs tab) —
    it resolves a model id to a model name, then asks here for what every
    provider that has calibrated it reported.
    """
    _require_internal_secret(request)

    with DBManager() as db:
        rows = db.get_calibration_probe_logs_by_model(model_name)
    return JSONResponse(status_code=200, content=jsonable_encoder({"logs": rows}))


@router.get("/internal/calibration_probe_logs/fetch", tags=["admin"])
async def internal_fetch_calibration_log(provider_id: int, model_name: str, request: Request):
    """On-demand fetch of a model's full calibration log from the worker.

    Backs the Download-full-logs button: successful runs skip storing
    log_text, so this re-reads the on-disk log live. Pure file read, no
    GPU impact; needs the worker online and not yet recalibrated since.
    """
    _require_internal_secret(request)

    try:
        result = await _main._logosnode_registry.send_command(
            provider_id,
            "get_calibration_log",
            params={"model_name": model_name},
            timeout_seconds=20,
        )
    except LogosNodeOfflineError as exc:
        return admin_error_response(503, str(exc) or "Worker not connected")
    except LogosNodeCommandError as exc:
        return admin_error_response(404, str(exc))

    return JSONResponse(status_code=200, content=jsonable_encoder({"log_text": result.get("log_text", "")}))


@router.get("/internal/compatibility_precheck", tags=["admin"])
async def internal_compatibility_precheck(model_name: str, request: Request, provider_id: int | None = None):
    """On-demand HF compatibility check for one model, across one or all
    connected logosnode workers.

    Unlike calibration itself, this is safe to call any time — including
    during the day, with live traffic on the nodes — because the worker-side
    check (run_compatibility_precheck) never touches vLLM or lanes: it's
    only an HF metadata fetch plus a read-only nvidia-smi query. Omitting
    provider_id fans out across every connected worker, answering "would
    this model run on ANY node" rather than requiring the caller to already
    know which one to ask.
    """
    _require_internal_secret(request)

    provider_ids = [provider_id] if provider_id is not None else _main._logosnode_registry.active_provider_ids()
    if not provider_ids:
        return JSONResponse(status_code=200, content={"model": model_name, "results": []})

    async def _check_one(pid: int) -> dict[str, Any]:
        pname = _resolve_provider_name(pid)
        try:
            result = await _main._logosnode_registry.send_command(
                pid, "run_compatibility_precheck", params={"model": model_name}, timeout_seconds=30
            )
            # A worker reply with "result": null bypasses send_command's
            # dict type hint (a present null isn't its .get() default) and
            # would otherwise raise **result below, outside this try —
            # taking every other provider's result down with it.
            if not isinstance(result, dict):
                return {
                    "provider_id": pid,
                    "provider_name": pname,
                    "ok": False,
                    "error": f"Worker returned an unexpected response type: {type(result).__name__}",
                }
            return {"provider_id": pid, "provider_name": pname, **result}
        except LogosNodeOfflineError:
            return {"provider_id": pid, "provider_name": pname, "ok": False, "error": "Worker not connected"}
        except LogosNodeCommandError as exc:
            return {"provider_id": pid, "provider_name": pname, "ok": False, "error": str(exc)}
        except Exception as exc:  # noqa: BLE001
            # An unexpected failure for one provider must not lose the
            # results already gathered for every other one — see below.
            logger.exception("[Precheck] unexpected failure checking provider %s for %s", pid, model_name)
            return {"provider_id": pid, "provider_name": pname, "ok": False, "error": f"Unexpected error: {exc}"}

    results = await asyncio.gather(*(_check_one(pid) for pid in provider_ids))
    return JSONResponse(status_code=200, content=jsonable_encoder({"model": model_name, "results": list(results)}))


@router.post("/internal/model_benchmarks/datasets/search", tags=["admin"])
async def internal_search_benchmark_datasets(data: DatasetSearchRequest, request: Request):
    """Search public Hugging Face datasets for the benchmark picker."""
    _require_internal_secret(request)
    return await search_datasets(data.query, data.cursor)


@router.post("/internal/model_benchmarks/datasets/metadata", tags=["admin"])
async def internal_benchmark_dataset_metadata(data: DatasetMetadataRequest, request: Request):
    """Inspect dataset columns and splits without downloading the dataset."""
    _require_internal_secret(request)
    return await dataset_metadata(data.dataset, data.subset, data.split)


@router.post("/internal/model_benchmarks/limits", tags=["admin"])
async def internal_benchmark_worker_limits(data: BenchmarkLimitsRequest, request: Request):
    _require_internal_secret(request)
    with DBManager() as db:
        target = db.get_model_provider_benchmark_target(data.model_provider_id)
    if target is None:
        raise HTTPException(status_code=404, detail="Provider-model pair not found")
    snapshot = _main._logosnode_registry.peek_runtime_snapshot(int(target["provider_id"]))
    if not _logosnode_snapshot_is_connected(snapshot):
        raise HTTPException(status_code=503, detail="Worker is offline. Hardware limits are unavailable.")
    return worker_limits(snapshot, str(target["model_name"]))


@router.post("/internal/model_benchmarks/run", tags=["admin"])
async def internal_run_model_benchmark(data: InternalBenchmarkRequest, request: Request):
    """Queue a configured GuideLLM run for one exact provider-model pair."""
    _require_internal_secret(request)

    configurations = data.batch.configurations if data.batch else [data]
    if not NIGHTLY_CONTEXT.get() and any(
        settings.serving_overrides.speculative_config is not None for settings in configurations
    ):
        raise HTTPException(status_code=400, detail="Speculative decoding overrides are available to Nightly only.")
    checked_datasets = {}
    for settings in configurations:
        if settings.workload_id:
            continue
        key = (settings.dataset, settings.subset, settings.split)
        if key not in checked_datasets:
            checked_datasets[key] = await dataset_metadata(*key)
        if settings.text_column not in checked_datasets[key]["text_columns"]:
            raise HTTPException(status_code=400, detail="Select a valid text column for the dataset.")

    checked_cloud_target = None
    while True:
        # One orchestrator process owns benchmark execution. Serialize the short
        # check-and-create section in memory so simultaneous starts cannot both
        # admit a benchmark for the same provider.
        if not NIGHTLY_CONTEXT.get() and (
            (_main._calibration_orchestrator and _main._calibration_orchestrator.benchmarks_must_wait())
            or any(
                _main._logosnode_registry.is_calibrating(pid) for pid in _main._logosnode_registry.active_provider_ids()
            )
        ):
            raise HTTPException(status_code=409, detail="Calibration has priority over benchmarks")
        with _benchmark_admission_lock, DBManager() as db:
            if NIGHTLY_CONTEXT.get() and not can_start(local_now()):
                raise NightlyStopped("window_closed")
            target = db.get_model_provider_benchmark_target(data.model_provider_id)
            if target is None:
                raise HTTPException(status_code=404, detail="Provider-model pair not found")
            provider_id = int(target["provider_id"])
            if not NIGHTLY_CONTEXT.get() and not nightly_store.manual_admission(db, provider_id):
                raise HTTPException(status_code=409, detail="Maintenance capacity or the selected worker is reserved")
            provider_type = _normalize_provider_type(str(target.get("provider_type") or ""))
            target_identity = (provider_id, target["model_id"]) if provider_type == "cloud" else None
            if checked_cloud_target is not None and checked_cloud_target != target_identity:
                raise HTTPException(
                    status_code=409, detail="Benchmark target changed during admission. Retry the request."
                )
            for settings in configurations:
                if settings.workload_id:
                    from logos.benchmarks import workloads

                    if provider_type != "logosnode":
                        raise HTTPException(status_code=400, detail="Request replay requires a Logos worker")
                    try:
                        workload = workloads.load(settings.workload_id, target["model_id"])
                        if settings.samples != workload["request_count"]:
                            raise ValueError("Sample size must equal the frozen request count")
                    except ValueError as exc:
                        raise HTTPException(status_code=400, detail=str(exc)) from exc
            if any(s.serving_overrides.model_dump(exclude_none=True) for s in configurations) and (
                provider_type != "logosnode" or _main._capacity_planner is None
            ):
                raise HTTPException(
                    status_code=400, detail="Serving overrides require a Logos worker with capacity planning"
                )
            if provider_type == "logosnode" and _main._capacity_planner is None:
                raise HTTPException(status_code=503, detail="Benchmark lane preparation is unavailable")
            endpoint = str(target.get("target") or "").strip()
            if provider_type != "logosnode" and not endpoint.startswith(("http://", "https://")):
                raise HTTPException(status_code=409, detail="Provider-model pair has no valid endpoint")
            api_key = str(target.get("api_key") or "").strip()
            if provider_type != "logosnode" and api_key and not credential_transport_is_secure(endpoint):
                raise HTTPException(
                    status_code=409,
                    detail="Provider credentials require HTTPS (plain HTTP is allowed only on loopback)",
                )

            owner = benchmark_reservations.provider_owner(provider_id)
            owns_nightly_reservation = NIGHTLY_CONTEXT.get() and owner == -data.model_provider_id
            if provider_type == "logosnode" and owner is not None and not owns_nightly_reservation:
                raise HTTPException(
                    status_code=409, detail="A benchmark still owns this worker. Wait for cleanup to finish."
                )
            active = db.find_active_model_benchmark_job(provider_id)
            if active is not None:
                return JSONResponse(
                    status_code=409,
                    content=jsonable_encoder(
                        {
                            "error": f"A benchmark is already running on {target['provider_name']}",
                            "job_id": active["id"],
                            "status": active["status"],
                        }
                    ),
                )
            runtime_snapshot = _main._logosnode_registry.peek_runtime_snapshot(provider_id)
            if provider_type == "logosnode":
                if runtime_snapshot is None or not _logosnode_snapshot_is_connected(runtime_snapshot):
                    raise HTTPException(status_code=503, detail=f"Provider {target['provider_name']} is offline")
                if not runtime_snapshot.get("first_status_received"):
                    raise HTTPException(status_code=503, detail="Provider has not sent its first status yet")

            model_name = str(target["model_name"])
            pinned_lane = (
                benchmark_reservations.pinned_lane(provider_id, model_name) if owns_nightly_reservation else None
            )
            if provider_type == "logosnode" and NIGHTLY_CONTEXT.get() and pinned_lane is None:
                raise HTTPException(status_code=409, detail="Nightly benchmark no longer owns its pinned lane")
            try:
                baseline_config = NIGHTLY_BASELINE_CONFIG.get() if owns_nightly_reservation else None
                limits = worker_limits(
                    runtime_snapshot, model_name, lane_id=pinned_lane, baseline_config=baseline_config
                )
                for settings in configurations:
                    validate_worker_overrides(settings.serving_overrides, limits, nightly=owns_nightly_reservation)
            except ValueError as exc:
                raise HTTPException(status_code=400, detail=str(exc)) from exc
            except RuntimeError as exc:
                raise HTTPException(status_code=409, detail=str(exc)) from exc
            serving_configuration = limits["current"]
            job_payload = {
                "nightly": NIGHTLY_CONTEXT.get(),
                "model_provider_id": data.model_provider_id,
                "provider_id": provider_id,
                "provider_name": target["provider_name"],
                "model_id": target["model_id"],
                "model_name": model_name,
                **data.model_dump(exclude={"model_provider_id", "samples", "max_output_tokens"}),
                "samples": data.samples,
                "max_output_tokens": data.max_output_tokens,
                "provider_session_id": runtime_snapshot.get("session_id") if runtime_snapshot else None,
            }
            if provider_type != "cloud" or checked_cloud_target is not None:
                job_id = db.create_job_record(
                    payload=job_payload,
                    api_key_id=None,
                    team_id=None,
                    user_id=None,
                    environment="model-provider-benchmark",
                    commit=NIGHTLY_JOB_KIND.get() is None,
                )
                if kind := NIGHTLY_JOB_KIND.get():
                    nightly_store.journal_job(db, data.model_provider_id, job_id, kind)
                if not NIGHTLY_CONTEXT.get() and _main._maintenance_coordinator:
                    nightly_store.claim_benchmark(db, job_id, provider_id)
                break

        # A cloud benchmark can make several billable calls. Check spend
        # before starting it. Repeat the synchronous checks after I/O:
        # another start may have created a job or the deployment may have moved.
        await provider_spend.check(provider_id)
        checked_cloud_target = target_identity

    is_internal_worker_benchmark = provider_type == "logosnode"
    benchmark_target = (
        internal_benchmark_target(job_id) if is_internal_worker_benchmark else resolve_benchmark_target(endpoint)
    )
    request_headers = (
        benchmark_affinity_headers(
            secret=_INTERNAL_SECRET,
            job_id=job_id,
            provider_id=provider_id,
            model=model_name,
        )
        if is_internal_worker_benchmark
        else None
    )

    def read_serving_configuration():
        if pinned_lane is not None and benchmark_reservations.pinned_lane(provider_id, model_name) != pinned_lane:
            raise RuntimeError("Nightly benchmark no longer owns its pinned lane")
        return extract_serving_configuration(
            _main._logosnode_registry.peek_runtime_snapshot(provider_id), model_name, lane_id=pinned_lane
        )

    async def execute_run(
        settings: BenchmarkRunSettings | InternalBenchmarkRequest,
        progress: dict[str, int] | None = None,
        finalize: bool = True,
    ) -> int | None:
        if request_headers is not None and _main._capacity_planner is not None:

            async def worker_preparer() -> bool:
                if not settings.serving_overrides.model_dump(exclude_none=True):
                    return await _main._capacity_planner.prepare_benchmark_lane(provider_id, model_name)

                def report_preparation_stage(stage: str) -> None:
                    with DBManager() as db:
                        db.update_job_status(
                            job_id,
                            JobStatus.RUNNING.value,
                            result_payload={
                                **(progress or {}),
                                "stage": stage,
                                "started_samples": 0,
                                "total_samples": settings.samples,
                            },
                        )

                return await _main._capacity_planner.prepare_configured_benchmark_lane(
                    provider_id,
                    model_name,
                    settings.serving_overrides,
                    progress_callback=report_preparation_stage,
                    **({"baseline_config": baseline_config} if baseline_config is not None else {}),
                )

        else:
            worker_preparer = None

        return await run_benchmark_job(
            job_id=job_id,
            model_provider_id=data.model_provider_id,
            target=benchmark_target,
            model=model_name,
            api_key=None if is_internal_worker_benchmark else api_key or None,
            samples=settings.samples,
            settings=settings,
            max_output_tokens=settings.max_output_tokens,
            serving_configuration=serving_configuration,
            serving_configuration_getter=read_serving_configuration,
            request_headers=request_headers,
            worker_preparer=worker_preparer,
            worker_session_is_current=(
                (
                    lambda: (_main._logosnode_registry.peek_runtime_snapshot(provider_id) or {}).get("session_id")
                    == job_payload["provider_session_id"]
                )
                if is_internal_worker_benchmark
                else None
            ),
            **({"batch_progress": progress, "finalize": finalize} if progress else {}),
        )

    if is_internal_worker_benchmark:
        benchmark_reservations.reserve(
            provider_id,
            model_name,
            job_id,
            nightly_owner=-data.model_provider_id if owns_nightly_reservation else None,
        )

    async def nightly_run():
        progress = RunProgress(data.samples)
        PROGRESS[job_id] = progress
        try:
            return await supervise(
                lambda: execute_run(data), progress, lambda: nightly_store.status(data.model_provider_id)["enabled"]
            )
        except NightlyStopped as exc:
            with DBManager() as db:
                detail = exc.detail[:1000] if isinstance(exc, NightlyCapacityDeferred) else exc.reason
                db.update_job_status(job_id, "failed", error_message=detail)
            raise
        finally:
            PROGRESS.pop(job_id, None)

    async def manual_run():
        async def execute():
            return await (run_benchmark_batch(data.batch, execute_run) if data.batch else execute_run(data))

        if _main._maintenance_coordinator:
            return await _main._maintenance_coordinator.run_benchmark(job_id, execute)
        return await execute()

    task = asyncio.create_task(nightly_run() if NIGHTLY_CONTEXT.get() else manual_run())
    _background_tasks.add(task)
    _benchmark_tasks.add(task)
    _benchmark_tasks_by_job[job_id] = task
    if is_internal_worker_benchmark:
        _benchmark_sessions_by_job[job_id] = (provider_id, str(job_payload["provider_session_id"]))
    task.add_done_callback(lambda done, jid=job_id: _forget_benchmark_task(jid, done))
    if not NIGHTLY_CONTEXT.get() and _main._maintenance_coordinator:
        # Also release when cancellation happens before the coroutine starts.
        task.add_done_callback(lambda done, jid=job_id: nightly_store.release_benchmark(jid))
    return JSONResponse(
        status_code=202,
        content={
            "job_id": job_id,
            "status": "pending",
            "provider_id": provider_id,
            "provider_name": target["provider_name"],
            "model_provider_id": data.model_provider_id,
            "model_name": model_name,
        },
    )


@router.post("/internal/model_benchmarks/jobs/{job_id}/cancel", tags=["admin"])
async def internal_cancel_model_benchmark(job_id: int, request: Request):
    """Cancel one active benchmark and release its lease."""
    _require_internal_secret(request)
    if not _cancel_benchmark_job(job_id, "Benchmark cancelled by administrator"):
        raise HTTPException(status_code=404, detail="Active benchmark job not found")
    return {"job_id": job_id, "status": "failed"}


@router.post("/internal/model_benchmarks/jobs/{job_id}/v1/{path:path}", tags=["admin"])
async def internal_model_benchmark_completion(job_id: int, path: str, request: Request):
    """Execute one signed benchmark request without a user API key."""
    if path.strip("/") not in {"chat/completions", "messages"}:
        raise HTTPException(status_code=404, detail="Unsupported benchmark operation")

    try:
        body = await request.json()
    except json.JSONDecodeError as exc:
        raise HTTPException(status_code=400, detail="Invalid JSON body") from exc
    if not isinstance(body, dict):
        raise HTTPException(status_code=400, detail="JSON payload must be an object")

    headers = dict(request.headers)
    header_job_id = headers.get(BENCHMARK_JOB_HEADER)
    if header_job_id != str(job_id):
        raise HTTPException(status_code=401, detail="Invalid benchmark worker affinity")

    with DBManager() as db:
        job = db.get_job(job_id)
        payload = job.get("request_payload") if job else None
        if isinstance(payload, str):
            try:
                payload = json.loads(payload)
            except json.JSONDecodeError as exc:
                raise HTTPException(status_code=401, detail="Invalid benchmark worker affinity") from exc
        if not isinstance(payload, dict):
            raise HTTPException(status_code=401, detail="Invalid benchmark worker affinity")
        try:
            model_provider_id = int(payload["model_provider_id"])
        except (KeyError, TypeError, ValueError) as exc:
            raise HTTPException(status_code=401, detail="Invalid benchmark worker affinity") from exc
        target = db.get_model_provider_benchmark_target(model_provider_id)

    if target is None or _normalize_provider_type(str(target.get("provider_type") or "")) != "logosnode":
        raise HTTPException(status_code=404, detail="Benchmark worker deployment no longer exists")

    raw_deployments: list[Deployment] = [
        {
            "model_id": int(target["model_id"]),
            "provider_id": int(target["provider_id"]),
            "type": "logosnode",
            "model_name": target["model_name"],
            "provider_name": target["provider_name"],
            "privacy_level": target.get("privacy_level"),
            "cloud_provider_type": target.get("cloud_provider_type"),
            "base_url": target.get("base_url"),
        }
    ]
    required_provider_id = _benchmark_provider_affinity(headers, body, raw_deployments)
    deployments = await _filter_logosnode_deployments(raw_deployments, payload=body)
    if not deployments:
        raise HTTPException(status_code=503, detail="Selected benchmark worker is not serving the model")

    # This context is created only after the active job's HMAC and exact
    # provider-model pair have been validated above. It intentionally has no
    # user/team limits or billing identity: benchmarks are Logos-internal work.
    auth = AuthContext(
        key_value="",
        api_key_id=-job_id,
        api_key_name="internal-model-benchmark",
        key_type="internal",
        team_id=None,
        user_id=None,
        environment="model-provider-benchmark",
        log_level="FULL",
        settings={},
        default_priority=1,
    )
    request_id = secrets.token_urlsafe(16)
    try:
        benchmark_reservations.register_request(
            int(target["provider_id"]),
            str(target["model_name"]),
            job_id,
            request_id,
            guard=(lambda: nightly_store.benchmark_requests_allowed(job_id)) if payload.get("nightly") else None,
        )
    except RuntimeError as exc:
        raise HTTPException(status_code=409, detail=str(exc)) from exc
    with DBManager() as db:
        log_result, _ = db.log_usage(
            api_key_id=None,
            team_id=None,
            user_id=None,
            environment=auth.environment,
            log_level=auth.log_level,
            input_payload=sanitized_payload_for_logging(body),
            request_id=request_id,
            benchmark_job_id=job_id,
        )
    log_id = int(log_result["log-id"])
    response = await _execute_cancelling_on_disconnect(
        request,
        deployments=deployments,
        body=body,
        headers=headers,
        auth=auth,
        path=f"v1/{path.strip('/')}",
        log_id=log_id,
        request_id=request_id,
        required_provider_id=required_provider_id,
    )
    if headers.get("x-logos-benchmark-phase") == "measurement":
        return observe_response(response, job_id)
    return response


@router.post("/internal/logosnode/node_config/get", tags=["admin"])
async def internal_logosnode_node_config_get(data: InternalNodeConfigRequest, request: Request):
    """A node's configured models and revision (Spring, after the JWT)."""
    _require_internal_secret(request)
    config = await asyncio.to_thread(_load_node_config, data.provider_id)
    if config is None:
        return admin_error_response(404, f"Provider {data.provider_id} not found")
    return {"provider_id": data.provider_id, **config}


@router.post("/internal/logosnode/node_config/replace", tags=["admin"])
async def internal_logosnode_node_config_replace(data: InternalNodeConfigReplaceRequest, request: Request):
    """Replace a node's configured models (Spring, after the JWT)."""
    _require_internal_secret(request)
    return await save_node_config(data.provider_id, data.entries, data.expected_revision, data.user_id)


@router.post("/internal/logosnode/node_settings/get", tags=["admin"])
async def internal_logosnode_node_settings_get(data: InternalNodeConfigRequest, request: Request):
    """A node's settings and their revision (Spring)."""
    _require_internal_secret(request)
    settings = await asyncio.to_thread(_load_node_settings, data.provider_id)
    if settings is None:
        return admin_error_response(404, f"Provider {data.provider_id} not found")
    return {"provider_id": data.provider_id, **settings}


@router.post("/internal/logosnode/node_settings/replace", tags=["admin"])
async def internal_logosnode_node_settings_replace(data: InternalNodeSettingsReplaceRequest, request: Request):
    """Replace a node's settings (Spring, after the JWT)."""
    _require_internal_secret(request)
    return await save_node_settings(data.provider_id, data.settings, data.expected_revision, data.user_id)


def _gather_insights(provider_id: int, config: Dict[str, Any], snapshot: dict | None) -> Dict[str, Any]:
    """Collect what the editor shows next to the settings (blocking)."""
    registry = _main._logosnode_registry
    supports = {
        action: registry.supports_action(provider_id, action)
        for action in (SYNC_NODE_CONFIG_ACTION, VALIDATE_NODE_CONFIG_ACTION)
    }
    with DBManager() as db:
        sources = db.get_node_config_sources(provider_id)
        rows = db.get_central_model_profiles(provider_id)
        pairs = db.get_model_provider_pairs(provider_id)
        known = [entry["model_name"] for entry in config["entries"]] + [row["model_name"] for row in rows]
        known += list(pairs)
        known.extend((snapshot or {}).get("capabilities_models") or [])
        known.extend((snapshot or {}).get("configured_models") or [])
        model_ids = db.get_catalog_model_ids(sorted(set(known)))
    profiles = {row["model_name"]: effective_profile(provider_id, row) for row in rows}
    calibrated_at = {row["model_name"]: row.get("cal_calibrated_at") for row in rows}
    gpu_slices = {row["model_name"]: row.get("slice_gpu_count") for row in rows}
    summaries = nightly_store.selection_summaries(list(pairs.values()))
    chosen = {
        model: [
            row["benchmark_id"]
            for row in (summaries[pair_id]["best_eligible"], summaries[pair_id]["best_observed"])
            if row
        ]
        for model, pair_id in pairs.items()
    }
    with DBManager() as db:
        runs = db.get_benchmark_runs(sorted({run_id for ids in chosen.values() for run_id in ids}))
    benchmarks: Dict[str, Any] = {
        model: benchmark_view(
            summaries[pair_id],
            {run_id: runs[run_id] for run_id in chosen[model] if run_id in runs},
            extract_serving_configuration(snapshot, model),
        )
        for model, pair_id in pairs.items()
    }
    calibrating = any(claim["provider_id"] == provider_id for claim in nightly_store.calibration_claims())
    return build_insights(
        provider_id=provider_id,
        config=config,
        sources=sources,
        profiles=profiles,
        calibrated_at=calibrated_at,
        snapshot=snapshot,
        supports=supports,
        calibrating=calibrating,
        calibrating_model=registry.calibrating_model(provider_id),
        benchmarks=benchmarks,
        model_ids=model_ids,
        gpu_slices=gpu_slices,
    )


@router.post("/internal/logosnode/node_config/insights", tags=["admin"])
async def internal_logosnode_node_config_insights(data: InternalNodeConfigInsightsRequest, request: Request):
    """Measured and benchmarked values of a node's models (Spring)."""
    _require_internal_secret(request)
    config = await asyncio.to_thread(_load_node_config, data.provider_id)
    if config is None:
        return admin_error_response(404, f"Provider {data.provider_id} not found")
    registry = _main._logosnode_registry
    snapshot = None
    if registry.is_provider_online(data.provider_id):
        snapshot = await registry.inspect_runtime_snapshot(data.provider_id, refresh=False)
    insights = await asyncio.to_thread(_gather_insights, data.provider_id, config, snapshot)
    if data.lane_model:
        selected = next((model for model in insights["models"] if model["model_name"] == data.lane_model), None)
        if selected is not None:
            planner = _main._capacity_planner
            planned = planner.manual_lane_default(data.provider_id, data.lane_model) if planner is not None else {}
            configured_kv = selected["configured_kv"]
            if isinstance(configured_kv, str):
                # The worker normalizes saved overrides before passing them to vLLM.
                configured_kv = configured_kv.strip().upper()
            selected["manual_lane_default_kv_bytes"] = parse_vllm_cache_bytes(
                configured_kv or planned.get("kv_cache_memory_bytes")
            )
            selected["manual_lane_default_context"] = selected["configured_context"] or planned.get("max_model_len")
    return insights


def _why_not_calibrated(model: str, snapshot: Dict[str, Any], needing: List[str], skip_models: List[str]) -> str | None:
    """Why one model cannot be calibrated now, in words for the admin; None when it can.

    A model the worker would skip must not be reported as started: the session
    would end at once and nothing would be measured.
    """
    configured = snapshot.get("configured_models") or snapshot.get("capabilities_models") or []
    if model not in configured:
        return f"{model} is not configured on this worker."
    profiles = (snapshot.get("runtime") or {}).get("model_profiles")
    profile = profiles.get(model) if isinstance(profiles, dict) else None
    if isinstance(profile, dict) and profile.get("calibration_unsupported"):
        detail = profile.get("calibration_unsupported_reason")
        return f"Calibration is not supported for {model}" + (f": {detail}" if detail else ".")
    if model in skip_models:
        return f"{model} needs more memory than this node is known to have, so it cannot be calibrated here."
    if model not in needing:
        return f"{model} does not need calibration."
    return None


@router.post("/internal/logosnode/calibrate_uncalibrated", tags=["admin"])
async def internal_logosnode_calibrate_uncalibrated(data: InternalCalibrateRequest, request: Request):
    """Calibrate uncalibrated models on a worker, called by Spring after JWT validation."""
    _require_internal_secret(request)
    if benchmark_reservations.is_nightly_reserved(data.provider_id):
        raise HTTPException(status_code=409, detail="Worker is reserved for nightly benchmarks")
    snap = _main._logosnode_registry.peek_runtime_snapshot(data.provider_id)
    if snap is None:
        return admin_error_response(503, "Worker not connected")
    if not snap.get("first_status_received"):
        return admin_error_response(503, "Worker has not sent its first status yet")
    models = _find_uncalibrated_models_on_provider(data.provider_id)
    skip_models = _capacity_skip_models(data.provider_id)
    if data.model:
        reason = _why_not_calibrated(data.model, snap, models, skip_models)
        if reason:
            return {"message": reason, "count": 0, "models": []}
        models = [data.model]
    if not models:
        return {"message": "No uncalibrated models on this worker", "count": 0, "models": []}
    return await _start_calibration_session(data.provider_id, models, skip_models, only_these=bool(data.model))


def _capacity_skip_models(provider_id: int) -> list[str]:
    if _main._calibration_orchestrator is None:
        return []
    return sorted(_main._calibration_orchestrator._capacity_skip_models(provider_id))


async def _start_calibration_session(
    provider_id: int,
    models: List[str],
    skip_models: List[str],
    *,
    only_these: bool,
    extra: Dict[str, Any] | None = None,
):
    """Ask the worker to calibrate; with only_these, exactly ``models``, otherwise whatever needs it.

    ``extra`` goes into the answer, the error answers included.
    """
    extra = extra or {}
    sleep_level = (
        _main._calibration_orchestrator._config.sleep_level if _main._calibration_orchestrator is not None else 1
    )
    pname = _resolve_provider_name(provider_id)
    try:
        await _main._logosnode_registry.send_command(
            provider_id,
            "start_calibration_session",
            params={
                "sleep_level": sleep_level,
                "skip_models": skip_models,
                **({"models": models} if only_these else {}),
            },
            timeout_seconds=30,
        )
    except LogosNodeOfflineError as exc:
        logger.warning("Internal calibrate-uncalibrated: provider=%s offline: %s", pname, exc)
        return _admin_error(503, "Worker not connected", extra)
    except LogosNodeCommandError as exc:
        logger.warning(
            "Internal calibrate-uncalibrated: start_calibration_session refused on provider=%s: %s", pname, exc
        )
        return _admin_error(409, str(exc), extra)
    logger.info(
        "Internal calibrate-uncalibrated: session started on provider=%s (%d candidate model(s))", pname, len(models)
    )
    return {
        "message": f"Calibration session started on {pname} ({len(models)} candidate model(s))",
        "count": len(models),
        "models": models,
        **extra,
    }


def _admin_error(status_code: int, message: str, extra: Dict[str, Any]) -> JSONResponse:
    return JSONResponse(status_code=status_code, content={"error": message, **extra})


def _snapshot_marks_unsupported(snapshot: Dict[str, Any], model: str) -> bool:
    profiles = (snapshot.get("runtime") or {}).get("model_profiles")
    profile = profiles.get(model) if isinstance(profiles, dict) else None
    return isinstance(profile, dict) and bool(profile.get("calibration_unsupported"))


@router.post("/internal/logosnode/retry_calibration", tags=["admin"])
async def internal_logosnode_retry_calibration(data: InternalRetryCalibrationRequest, request: Request):
    """Drop a node's unsupported verdict for one model and calibrate the model again.

    For a verdict that no longer holds, such as an architecture that a newer
    vLLM build implements. The node's runtime snapshot keeps the verdict until
    its next status, so a separate calibrate request right after the clear would
    still be refused: this endpoint starts the calibration itself.

    The worker skips a model as long as its own copy of the verdict stands, so
    the cleared profile must reach it before the calibration starts. When that
    delivery fails, a second request delivers it again, even though the stored
    verdict is gone by then. Every answer says in ``verdict_cleared`` whether
    this request removed the stored verdict, for the audit trail of the caller.
    """
    _require_internal_secret(request)
    if benchmark_reservations.is_nightly_reserved(data.provider_id):
        raise HTTPException(status_code=409, detail="Worker is reserved for nightly benchmarks")
    snap = _main._logosnode_registry.peek_runtime_snapshot(data.provider_id)
    if snap is None:
        return admin_error_response(503, "Worker not connected")
    if not snap.get("first_status_received"):
        return admin_error_response(503, "Worker has not sent its first status yet")
    configured = snap.get("configured_models") or snap.get("capabilities_models") or []
    if data.model not in configured:
        return {"message": f"{data.model} is not configured on this worker.", "count": 0, "models": []}
    pname = _resolve_provider_name(data.provider_id)
    cleared = await asyncio.to_thread(clear_unsupported_in_db, data.provider_id, data.model) is not None
    if not cleared and not _snapshot_marks_unsupported(snap, data.model):
        return admin_error_response(404, f"{data.model} is not marked unsupported on this worker")
    extra = {"verdict_cleared": cleared}
    if cleared:
        logger.info("Internal retry-calibration: cleared the unsupported verdict of %s on %s", data.model, pname)
    profile_sync.write_cache.forget(data.provider_id, data.model)
    try:
        await profile_sync.push_profiles(data.provider_id, [data.model], strict=True)
    except ProfileDeliveryError as exc:
        logger.warning("Internal retry-calibration: profile of %s not delivered to %s: %s", data.model, pname, exc)
        return _admin_error(
            503, f"The worker did not confirm the cleared verdict ({exc}). Retry the calibration again.", extra
        )
    skip_models = _capacity_skip_models(data.provider_id)
    if data.model in skip_models:
        return {
            "message": (
                f"{data.model} needs more memory than this node is known to have, so it cannot be calibrated here."
            ),
            "count": 0,
            "models": [],
            **extra,
        }
    return await _start_calibration_session(data.provider_id, [data.model], skip_models, only_these=True, extra=extra)


@router.post("/internal/logosnode/stop_calibration", tags=["admin"])
async def internal_logosnode_stop_calibration(data: InternalStopCalibrationRequest, request: Request):
    """Cancel a worker's in-progress calibration session, called by Spring after JWT validation.

    The worker owns the teardown via cancel_event; nothing partial is
    written for the model in progress — it's just left uncalibrated for
    a later session.
    """
    _require_internal_secret(request)
    snap = _main._logosnode_registry.peek_runtime_snapshot(data.provider_id)
    if snap is None:
        return admin_error_response(503, "Worker not connected")
    pname = _resolve_provider_name(data.provider_id)
    try:
        result = await _main._logosnode_registry.send_command(
            data.provider_id,
            "stop_calibration_session",
            timeout_seconds=30,
        )
    except LogosNodeOfflineError as exc:
        logger.warning("Internal stop-calibration: provider=%s offline: %s", pname, exc)
        return admin_error_response(503, "Worker not connected")
    except LogosNodeCommandError as exc:
        logger.warning("Internal stop-calibration: stop_calibration_session failed on provider=%s: %s", pname, exc)
        return admin_error_response(409, str(exc))
    was_active = bool(result.get("was_active", False))
    current_model = result.get("current_model")
    logger.info(
        "Internal stop-calibration: provider=%s was_active=%s current_model=%s",
        pname,
        was_active,
        current_model or "<none>",
    )
    result = {
        "message": (
            f"Calibration session on {pname} cancelled (was calibrating {current_model})"
            if was_active
            else f"No calibration session was running on {pname}"
        ),
        "was_active": was_active,
        "current_model": current_model,
    }
    return JSONResponse(content=result, status_code=200)


@router.get("/internal/maintenance/status", tags=["admin"])
async def internal_maintenance_status(request: Request):
    """What holds the cluster-wide maintenance slot: calibrations, benchmarks and nightly recoveries."""
    _require_internal_secret(request)
    if _main._maintenance_coordinator is None:
        raise HTTPException(status_code=503, detail="Maintenance coordination is unavailable")
    status = _main._maintenance_coordinator.slot_status()
    for holder in status["calibrations"] + status["benchmarks"] + status["recoveries"]:
        if not holder.get("provider_name") and holder.get("provider_id") is not None:
            holder["provider_name"] = _resolve_provider_name(int(holder["provider_id"]))
    status["node_maintenance"] = _main._node_maintenance.admin_status() if _main._node_maintenance else []
    return jsonable_encoder(status)


def release_node_maintenance(data: ReleaseNodeMaintenanceRequest):
    """Release the selected lease, preserving newer deployments when the operator view is stale."""
    if _main._node_maintenance is None:
        raise HTTPException(status_code=503, detail="Node maintenance is unavailable")
    try:
        return _main._node_maintenance.admin_release(data.provider_id, data.deployment_id)
    except LookupError as exc:
        raise HTTPException(status_code=404, detail=str(exc)) from exc
    except MaintenanceBusyError as exc:
        raise HTTPException(status_code=409, detail=str(exc)) from exc


@router.post("/internal/maintenance/node/release", tags=["admin"])
async def internal_release_node_maintenance(data: ReleaseNodeMaintenanceRequest, request: Request):
    """Release a node lease after the application server has checked the administrator's role."""
    _require_internal_secret(request)
    return release_node_maintenance(data)


@router.post("/internal/maintenance/calibration/release", tags=["admin"])
async def internal_release_calibration_claim(data: InternalReleaseCalibrationClaimRequest, request: Request):
    """Release one calibration claim after a normal stop, on an administrator's request."""
    _require_internal_secret(request)
    if _main._maintenance_coordinator is None:
        raise HTTPException(status_code=503, detail="Maintenance coordination is unavailable")
    try:
        result = await _main._maintenance_coordinator.release_claim(data.provider_id, data.claim_token)
    except LookupError as exc:
        raise HTTPException(status_code=404, detail=str(exc)) from exc
    except MaintenanceBusyError as exc:
        raise HTTPException(status_code=409, detail=str(exc)) from exc
    pname = _resolve_provider_name(data.provider_id)
    message = (
        f"Calibration claim on {pname} released without confirmation from the worker"
        if result["forced"]
        else f"Calibration on {pname} stopped and its claim released"
    )
    return {**result, "provider_id": data.provider_id, "message": message}


@router.post("/internal/maintenance/recovery/release", tags=["admin"])
async def internal_release_recovery(data: InternalReleaseRecoveryRequest, request: Request):
    """Release a nightly recovery journal, on an administrator's request."""
    _require_internal_secret(request)
    if _main._maintenance_coordinator is None:
        raise HTTPException(status_code=503, detail="Maintenance coordination is unavailable")
    try:
        result = await _main._maintenance_coordinator.release_recovery(data.model_provider_id, data.force)
    except LookupError as exc:
        raise HTTPException(status_code=404, detail=str(exc)) from exc
    except MaintenanceBusyError as exc:
        raise HTTPException(status_code=409, detail=str(exc)) from exc
    message = (
        "Nightly recovery released without confirming the original settings"
        if result["forced"]
        else "Nightly recovery released; the worker runs its original settings"
    )
    return {**result, "model_provider_id": data.model_provider_id, "message": message}


@router.post("/internal/logosnode/lanes/delete", tags=["admin"])
async def internal_logosnode_delete_lane(data: InternalDeleteLaneRequest, request: Request):
    """Unload a lane on a worker, called by Spring after JWT validation."""
    _require_internal_secret(request)
    return await _delete_lane(data.provider_id, data.lane_id)


async def _delete_lane(provider_id: int, lane_id: str, expected_model: str | None = None):
    """Unload a lane on purpose: it leaves the restore records, and a locked lane does not come back.

    With ``expected_model`` the worker unloads the lane only while it still serves that model: a lane reconfigured
    to another model after the caller looked is left alone.
    """
    attempt = None
    if _main._capacity_planner is not None:
        # An operator unloads on purpose: a locked lane must not come back.
        try:
            attempt = await _main._capacity_planner.forget_restored_lane(provider_id, lane_id)
        except RestoreRecordError as exc:
            return admin_error_response(503, str(exc))
    dispatched = []
    planner = _main._capacity_planner
    try:
        result = await _dispatch_logosnode_command(
            provider_id=provider_id,
            action="delete_lane",
            params={"lane_id": lane_id, **({"expected_model": expected_model} if expected_model else {})},
            on_dispatched=dispatched.append,
        )
    except BaseException:
        # Cancelled before an answer: settle the attempt all the same, or the
        # live lane would stay out of the restore records.
        if planner is not None and attempt is not None:
            await asyncio.shield(
                planner.settle_unload_attempt(provider_id, lane_id, attempt, dispatched[0] if dispatched else None)
            )
        raise
    # Not unloaded, or not known yet: one never sent records the lane again,
    # a sent one is decided by its answer, also a late one.
    if planner is not None and attempt is not None and getattr(result, "status_code", 200) >= 400:
        await planner.settle_unload_attempt(provider_id, lane_id, attempt, dispatched[0] if dispatched else None)
    return result


@router.post("/internal/logosnode/lanes/add", tags=["admin"])
async def internal_logosnode_add_lane(data: InternalAddLaneRequest, request: Request):
    """Manually load a single lane on a worker, called by Spring after JWT validation."""
    _require_internal_secret(request)

    model = str(data.lane.get("model") or "").strip()
    if not model:
        raise HTTPException(status_code=400, detail="lane.model is required")

    if _main._capacity_planner is None:
        raise HTTPException(status_code=503, detail="Capacity planner not ready")

    # Answer a refusal synchronously — a background task has nobody to report to.
    rejection = _main._capacity_planner.manual_load_rejection_reason(data.provider_id, model)
    if rejection is not None:
        raise HTTPException(status_code=409, detail=rejection)

    kv_cache_mib = data.lane.get("kv_cache_mib")
    if kv_cache_mib is not None:
        if isinstance(kv_cache_mib, bool) or not isinstance(kv_cache_mib, int) or kv_cache_mib <= 0:
            raise HTTPException(status_code=422, detail="KV cache must be a positive integer in MiB.")
        from logos.node_config_insights import configured_engine_value

        config = await asyncio.to_thread(_load_node_config, data.provider_id)
        if config is None:
            raise HTTPException(status_code=404, detail="Worker model configuration is unavailable.")
        entry = next((entry for entry in config.get("entries", []) if entry.get("model_name") == model), None)
        if configured_engine_value(entry, "kv_cache_memory_bytes") not in (None, ""):
            raise HTTPException(status_code=409, detail="This model has a fixed node KV cache. Clear it first.")
        context = _main._capacity_planner.manual_kv_context(data.provider_id, model, kv_cache_mib)
        if context is None:
            raise HTTPException(status_code=422, detail="Select a calibrated KV cache point for this worker and model.")
        if configured_engine_value(entry, "max_model_len") not in (None, "", context, str(context)):
            raise HTTPException(status_code=409, detail="The selected KV point does not match the fixed node context.")

    # Admit before answering 202: the check-and-claim is atomic on the event
    # loop, so a second click for the same model — or a load the planner is
    # already bringing up — meets the marker now and gets a 409 the operator
    # reads, instead of a 202 whose background task no-ops later and whose
    # outcome the operator's poll would have to wait on. A refused click must
    # not touch the recorded outcome either: it would reset a previous
    # attempt's terminal state with no task left to settle it.
    admission_rejection = _main._capacity_planner.manual_load_admission_rejection(data.provider_id, model)
    if admission_rejection is not None:
        raise HTTPException(status_code=409, detail=admission_rejection)

    # Record "running" BEFORE answering, not only once the background task
    # gets to it: the UI starts polling load_status as soon as it sees the 202,
    # and a gap between the two would let it read the previous attempt's
    # "failed" entry and show a stale failure for the fresh click.
    _main._capacity_planner.record_manual_load_outcome(data.provider_id, model, "running")

    # Loading a model takes minutes (the planner budgets 1800 s for the command),
    # far beyond any caller's HTTP read timeout, and holding a servlet thread
    # open that long per load is its own problem. So kick it off and return: the
    # lane appears in the lane-status stream the statistics page already
    # subscribes to, which is where the operator watches it come up.
    load_options = {} if kv_cache_mib is None else {"kv_cache_mib": kv_cache_mib}
    task = asyncio.create_task(_main._capacity_planner.load_lane_manually(data.provider_id, model, **load_options))
    _background_tasks.add(task)
    task.add_done_callback(_background_tasks.discard)
    # 202, not 200: the lane is not loaded when this returns, only scheduled.
    return JSONResponse(
        status_code=202,
        content={"status": "accepted", "model": model, "provider_id": data.provider_id},
    )


@router.post("/internal/logosnode/lanes/load_status", tags=["admin"])
async def internal_logosnode_lane_load_status(data: InternalLaneLoadStatusRequest, request: Request):
    """Outcome of the most recent manual load of a model, for the statistics UI.

    The "Load lane" endpoint answers 202 and runs the load in the background,
    where a refusal (no VRAM, worker rejection, ...) is currently only a log
    line. The UI polls this endpoint while its "Loading …" note is up and
    turns the note into the recorded error once the attempt is over.

    ``status`` is ``"running" | "succeeded" | "failed" | "unknown"`` — unknown
    means no manual load of this model is known to the planner (never clicked
    here, the entry expired, or the orchestrator restarted in between), which
    the UI must not render as a failure.
    """
    _require_internal_secret(request)

    model = str(data.model or "").strip()
    if not model:
        raise HTTPException(status_code=400, detail="model is required")
    if _main._capacity_planner is None:
        raise HTTPException(status_code=503, detail="Capacity planner not ready")

    # One shape for every answer — unknown included, with nulls — so the UI
    # can read the fields without checking the status first.
    outcome = _main._capacity_planner.get_manual_load_outcome(data.provider_id, model) or {}
    return {
        "status": outcome.get("status", "unknown"),
        "model": model,
        "provider_id": data.provider_id,
        "lane_id": outcome.get("lane_id"),
        "reason": outcome.get("reason"),
        "updated_at": outcome.get("updated_at"),
    }


@router.post("/internal/logosnode/lanes/sleep", tags=["admin"])
async def internal_logosnode_sleep_lane(data: InternalSleepLaneRequest, request: Request):
    """Sleep a lane on a worker, called by Spring after JWT validation.

    Level 1 keeps the weights resident in host memory, so the lane wakes in
    seconds; level 2 would release them and pay for a full reload on the next
    wake — a choice most operators cannot make well, so the button does not
    offer it and neither does this endpoint.

    In-flight requests are not refused: mode="wait" makes the worker drain
    them first and only sleep once the lane is idle (a request admitted
    between drain and sleep makes the worker skip the sleep and stay awake).
    The command therefore takes as long as the drain — the dispatch budget
    must cover it, which is why sleep_lane gets the same 120 s as the
    planner's own sleep commands.
    """
    _require_internal_secret(request)

    snap = _main._logosnode_registry.peek_runtime_snapshot(data.provider_id)
    if snap is None:
        return admin_error_response(503, "Worker not connected")
    if not snap.get("first_status_received"):
        return admin_error_response(503, "Worker has not sent its first status yet")
    lanes = (snap.get("runtime") or {}).get("lanes") or []
    lane = next(
        (item for item in lanes if isinstance(item, dict) and str(item.get("lane_id", "")) == data.lane_id),
        None,
    )
    if lane is None:
        return admin_error_response(404, f"Lane '{data.lane_id}' not found on this worker")
    # "unsupported" is the worker's resolved answer for "cannot sleep this
    # lane": enable_sleep_mode off for its model (per-model override or the
    # node-wide kill switch) or a non-vLLM lane. Dispatching would burn the
    # command budget to fail on the worker, so refuse synchronously with the
    # reason the panel can display.
    if str(lane.get("sleep_state", "")).strip().lower() == "unsupported":
        raise HTTPException(
            status_code=409,
            detail="Lane does not support sleep mode; its model is configured without enable_sleep_mode.",
        )
    return await _dispatch_logosnode_command(
        provider_id=data.provider_id,
        action="sleep_lane",
        params={"lane_id": data.lane_id, "level": 1, "mode": "wait"},
    )


# A restart answers within this budget; a longer start goes on in the background.
_LANE_RESTART_ANSWER_S = 100.0
# How long a lane taken out of the rotation may take to finish its requests.
_LANE_RESTART_IDLE_WAIT_S = 30.0
_LANE_RESTART_COMMAND_S = 900
_restarting_lanes: set[tuple[int, str]] = set()


def _snapshot_lane(provider_id: int, lane_id: str) -> dict | None:
    snap = _main._logosnode_registry.peek_runtime_snapshot(provider_id)
    lanes = ((snap or {}).get("runtime") or {}).get("lanes") or []
    return next((item for item in lanes if isinstance(item, dict) and str(item.get("lane_id", "")) == lane_id), None)


_BENCHMARK_RESERVED = "Worker is reserved for benchmarks. The lane was not restarted."


async def _restart_lane_from_config(provider_id: int, lane_id: str) -> dict:
    """Take the lane out of the rotation, wait until it is idle, and restart it from the node config.

    The planner's hold and the restart marker last until the worker has answered, also when the caller stopped
    waiting: a command that timed out here goes on restarting on the worker, and another restart or a request
    must not meet the lane meanwhile.
    """
    planner = _main._capacity_planner
    dispatched: list[asyncio.Future] = []
    planner._hold_lane_cold(provider_id, lane_id)

    def unmark() -> None:
        _restarting_lanes.discard((provider_id, lane_id))

    try:
        deadline = time.monotonic() + _LANE_RESTART_IDLE_WAIT_S
        while True:
            lane = _snapshot_lane(provider_id, lane_id)
            if lane is None:
                raise HTTPException(status_code=404, detail=f"Lane '{lane_id}' not found on this worker")
            busy = int(lane.get("active_requests", 0) or 0)
            if busy == 0:
                break
            if time.monotonic() >= deadline:
                raise HTTPException(
                    status_code=409,
                    detail=f"Lane '{lane_id}' still serves {busy} request(s). It was not restarted.",
                )
            await asyncio.sleep(1.0)
        # A benchmark may have reserved the worker while the lane drained.
        if benchmark_reservations.provider_owner(provider_id) is not None:
            raise HTTPException(status_code=409, detail=_BENCHMARK_RESERVED)
        try:
            return await _main._logosnode_registry.send_command(
                provider_id,
                action="reconfigure_lane",
                params={
                    "lane_id": lane_id,
                    "updates": {},
                    "require_idle": True,
                    "force_restart": True,
                    "from_node_config": True,
                },
                timeout_seconds=_LANE_RESTART_COMMAND_S,
                on_dispatched=dispatched.append,
            )
        except LogosNodeOfflineError as exc:
            raise HTTPException(status_code=503, detail=str(exc)) from exc
        except LogosNodeCommandError as exc:
            raise HTTPException(status_code=502, detail=str(exc)) from exc
    finally:
        # The guards go once the worker has answered (also a late answer, after the caller stopped waiting) and a
        # runtime status shows the outcome: a replacement that failed may have removed the lane, which the cached
        # status still advertises until then.
        settling = planner.release_lane_after_command(provider_id, lane_id, dispatched[0] if dispatched else None)
        if settling is None:
            unmark()
        else:
            settling.add_done_callback(lambda _task: unmark())


@router.post("/internal/logosnode/lanes/restart", tags=["admin"])
async def internal_logosnode_restart_lane(data: InternalRestartLaneRequest, request: Request):
    """Restart a lane in place from the stored node configuration, called by Spring after JWT validation.

    The lane keeps its id, GPUs, lock and place in the planner's records.
    Everything that makes a restart wrong is refused before the lane is
    touched: a benchmark reservation, a calibration, a cordoned worker or a
    lane that does not drain. A start that takes longer than the answer
    budget is answered 202 and finishes in the background.
    """
    _require_internal_secret(request)
    registry = _main._logosnode_registry
    snap = registry.peek_runtime_snapshot(data.provider_id)
    if snap is None:
        return admin_error_response(503, "Worker not connected")
    if not snap.get("first_status_received"):
        return admin_error_response(503, "Worker has not sent its first status yet")
    if _snapshot_lane(data.provider_id, data.lane_id) is None:
        return admin_error_response(404, f"Lane '{data.lane_id}' not found on this worker")
    if _main._capacity_planner is None:
        raise HTTPException(status_code=503, detail="Capacity planner not ready")
    # Any reservation of the worker counts: a manual benchmark holds one model, a nightly run the whole worker.
    if benchmark_reservations.provider_owner(data.provider_id) is not None:
        return admin_error_response(409, _BENCHMARK_RESERVED)
    if registry.is_calibrating(data.provider_id):
        return admin_error_response(409, "Worker is calibrating. The lane was not restarted.")
    if registry.is_cordoned(data.provider_id):
        return admin_error_response(409, "Worker is cordoned for maintenance. The lane was not restarted.")
    key = (data.provider_id, data.lane_id)
    if key in _restarting_lanes:
        return admin_error_response(409, f"Lane '{data.lane_id}' is already restarting.")
    _restarting_lanes.add(key)
    task = asyncio.create_task(_restart_lane_from_config(data.provider_id, data.lane_id))
    _background_tasks.add(task)
    task.add_done_callback(_background_tasks.discard)
    # An outcome nobody waits for any more is only logged.
    task.add_done_callback(lambda done: done.cancelled() or done.exception())
    try:
        result = await asyncio.wait_for(asyncio.shield(task), timeout=_LANE_RESTART_ANSWER_S)
    except asyncio.TimeoutError:
        return JSONResponse(status_code=202, content={"ok": True, "restarting": True, "lane_id": data.lane_id})
    except HTTPException as exc:
        return admin_error_response(exc.status_code, str(exc.detail))
    return JSONResponse(status_code=200, content={"ok": True, "restarted": True, "lane": result})


@router.post("/internal/logosnode/lanes/drain", tags=["admin"])
async def internal_logosnode_drain_lane(data: InternalDrainLaneRequest, request: Request):
    """Drain a busy lane, then sleep (or unload) it. Called by Spring after JWT validation.

    The manual sleep button is withheld from a lane that is still serving —
    a click there would block for the whole drain, and the worker's wait-mode
    drain would still drop stragglers once its budget runs out. This is the
    busy-lane counterpart: the planner marks the lane cold first, so no new
    requests are routed to it, waits for the in-flight ones to finish, and
    only then puts the lane to sleep — or unloads it when the host cannot
    afford a resident sleeper, or the lane's backend has no sleep mode at
    all. A lane that does not drain in time is left exactly as found: still
    awake, still serving, still routable.

    The ride is bounded by the planner's drain endpoint budget (the strict
    wait plus the terminal step's own drain, command and confirmation all
    spend one shared deadline), sized to stay under the servlet read timeout
    Spring keeps open for this call — hence the synchronous answer instead of
    a 202 with polling. The terminal step (sleep or unload) runs through the
    planner's confirmed executor, so the answer only arrives once the worker
    has actually reached the state, not merely accepted the command.
    """
    _require_internal_secret(request)

    snap = _main._logosnode_registry.peek_runtime_snapshot(data.provider_id)
    if snap is None:
        return admin_error_response(503, "Worker not connected")
    if not snap.get("first_status_received"):
        return admin_error_response(503, "Worker has not sent its first status yet")
    lanes = (snap.get("runtime") or {}).get("lanes") or []
    lane = next(
        (item for item in lanes if isinstance(item, dict) and str(item.get("lane_id", "")) == data.lane_id),
        None,
    )
    if lane is None:
        return admin_error_response(404, f"Lane '{data.lane_id}' not found on this worker")
    if _main._capacity_planner is None:
        raise HTTPException(status_code=503, detail="Capacity planner not ready")

    result = await _main._capacity_planner.drain_lane_manually(data.provider_id, data.lane_id)
    status = str(result.get("status") or "")
    if status in ("slept", "unloaded"):
        return JSONResponse(status_code=200, content=result)
    if status == "drain_timeout":
        return admin_error_response(409, result.get("error") or "Lane did not drain in time")
    return admin_error_response(502, result.get("error") or "Drain failed")


@router.post("/internal/logosnode/lanes/wake", tags=["admin"])
async def internal_logosnode_wake_lane(data: InternalWakeLaneRequest, request: Request):
    """Wake a sleeping lane on a worker, called by Spring after JWT validation."""
    _require_internal_secret(request)
    return await _dispatch_logosnode_command(
        provider_id=data.provider_id,
        action="wake_lane",
        params={"lane_id": data.lane_id},
    )
