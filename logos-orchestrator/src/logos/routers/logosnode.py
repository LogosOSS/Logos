"""Worker (LogosWorkerNode) provider endpoints under /logosdb/providers/logosnode."""

import asyncio
import copy
import json
import logging
import os
import secrets
from typing import Any, Dict

from fastapi import APIRouter, HTTPException, Request, WebSocket, WebSocketDisconnect
from fastapi.responses import JSONResponse

import logos.main as _main
from logos.capacity.capacity_planner import RestoreRecordError
from logos.client_address import is_trusted_proxy
from logos.dbutils.dbmanager import DBManager
from logos.dbutils.dbrequest import (
    AdminReleaseNodeMaintenanceRequest,
    LogosKeyModel,
    LogosNodeApplyLanesRequest,
    LogosNodeAuthRequest,
    LogosNodeCalibrationReservationRequest,
    LogosNodeClearUnsupportedRequest,
    LogosNodeConfigGetRequest,
    LogosNodeConfigImportRequest,
    LogosNodeConfigReplaceRequest,
    LogosNodeConfigRequest,
    LogosNodeDeleteLaneRequest,
    LogosNodeDeploymentReport,
    LogosNodeInvalidateCalibrationRequest,
    LogosNodeMaintenanceRequest,
    LogosNodeModelProfilesRequest,
    LogosNodeReconfigureLaneRequest,
    LogosNodeRegisterRequest,
    LogosNodeResetProfilesRequest,
    LogosNodeSettingsImportRequest,
    LogosNodeSleepLaneRequest,
    LogosNodeStatusRequest,
    LogosNodeWakeLaneRequest,
)
from logos.errors import admin_error_response
from logos.logosnode_registry import (
    LogosNodeCommandError,
    LogosNodeCommandRejectedError,
    LogosNodeOfflineError,
    LogosNodeSessionConflictError,
)
from logos.logosnode_snapshot import _LOGOSNODE_STATS_STALE_AFTER_SECONDS, _parse_iso_datetime
from logos.main import (
    _benchmark_sessions_by_job,
    _cancel_benchmark_job,
    _dispatch_logosnode_command,
    _find_uncalibrated_models_on_provider,
    _normalize_provider_type,
    _resolve_provider_name,
)
from logos.mlx_deployments import UPDATE_MLX_ACTION, relay_mlx_orders
from logos.model_profile_store import shared_profiles_enabled
from logos.model_profile_sync import profile_sync
from logos.node_config import (
    SYNC_NODE_CONFIG_ACTION,
    VALIDATE_NODE_CONFIG_ACTION,
    conflict_warnings,
    entry_errors,
    error_items,
    keep_stored_number_forms,
    name_errors,
)
from logos.node_settings import SETTING_KEYS, SYNC_NODE_SETTINGS_ACTION
from logos.node_settings import error_items as settings_error_items
from logos.node_settings import settings_errors
from logos.notifications import emit_notification, remote_code, resolve_notifications
from logos.notifications.deployment import deployment_notification
from logos.role_auth import require_logos_admin_key

logger = logging.getLogger("LogosLogger")

# One imported node setting may not be larger than this; a worker could otherwise store any amount of data.
_MAX_SETTING_BYTES = 64 * 1024

router = APIRouter()

# A worker's merged vLLM /metrics text is otherwise unbounded — several lanes'
# full native exposition text, forwarded as-is. Cap it well above any sane
# per-worker payload so a misbehaving or compromised worker can't inflate the
# orchestrator's own /metrics scrape with an unbounded blob.
_MAX_VLLM_METRICS_BYTES = 4 * 1024 * 1024


def _validated_vllm_metrics_text(value: Any, *, provider_id: int) -> str | None:
    """Return *value* if it's an acceptable vllm_metrics payload, else None.

    Rejects (and logs) anything that isn't a string, or a string over
    _MAX_VLLM_METRICS_BYTES, instead of forwarding it into the cache that
    every Prometheus scrape of this orchestrator reads from.
    """
    if not isinstance(value, str):
        logger.warning(
            "Dropping vllm_metrics from provider %s: metrics_text was %s, not a string",
            provider_id,
            type(value).__name__,
        )
        return None
    # Strict, not "ignore"/"surrogatepass": a lone surrogate is valid inside
    # a JSON string escape (e.g. an unpaired \uD800), but prometheus_client's
    # generate_latest() strictly UTF-8-encodes the merged exposition output
    # later — one such character reaching the cache in an otherwise-valid
    # HELP string or label would raise UnicodeEncodeError there and break
    # every scrape of this orchestrator's /metrics, not just this worker's
    # series. Rejecting it here, at the only point that still knows which
    # worker sent it, keeps that failure a dropped update instead of a
    # cluster-wide outage.
    try:
        encoded_length = len(value.encode("utf-8"))
    except UnicodeEncodeError:
        logger.warning(
            "Dropping vllm_metrics from provider %s: metrics_text contains an unpaired surrogate",
            provider_id,
        )
        return None
    if encoded_length > _MAX_VLLM_METRICS_BYTES:
        logger.warning(
            "Dropping oversized vllm_metrics from provider %s (over %d bytes)",
            provider_id,
            _MAX_VLLM_METRICS_BYTES,
        )
        return None
    return value


def _cancel_benchmarks_for_changed_session(provider_id: int, session_id: str | None) -> None:
    for job_id, (job_provider_id, expected_session_id) in list(_benchmark_sessions_by_job.items()):
        if job_provider_id == provider_id and expected_session_id != session_id:
            _cancel_benchmark_job(job_id, "Provider restarted or disconnected")


def republish_lane_snapshot(provider_id: int) -> None:
    """Capture a snapshot now because a lane's cold mark changed.

    The worker pushes its status only when it changes, so a mark set or
    cleared between two pushes would otherwise not reach the lane health
    panel until the worker's state moves on, and a lane already asleep
    could keep showing as draining.
    """
    try:
        loop = asyncio.get_running_loop()
    except RuntimeError:
        return
    task = loop.create_task(_republish_latest_runtime(provider_id))
    _main._background_tasks.add(task)
    task.add_done_callback(_main._background_tasks.discard)


async def _republish_latest_runtime(provider_id: int) -> None:
    # Read only now: a status captured since the mark changed must not be
    # overwritten by the older runtime under a newer timestamp.
    snapshot = _main._logosnode_registry.peek_runtime_snapshot(provider_id) or {}
    runtime = snapshot.get("runtime")
    if not isinstance(runtime, dict) or not runtime:
        return
    await profile_sync.capture_status(provider_id, runtime, cold_mark_changed=True)


def _key_report_of(payload: Dict[str, Any]) -> Dict[str, Any] | None:
    """The keys, GPU slices and fingerprints a status carries after they changed; None when it has none."""
    report = payload.get("key_report")
    if not isinstance(report, dict):
        return None
    return {
        "calibration_key_hashes": _string_map(report.get("calibration_key_hashes")),
        "slice_gpu_counts": _int_map(report.get("slice_gpu_counts")),
        "config_fingerprints": _string_map(report.get("config_fingerprints")),
    }


def _int_map(value: Any) -> Dict[str, int]:
    if not isinstance(value, dict):
        return {}
    return {str(k): v for k, v in value.items() if isinstance(v, int) and not isinstance(v, bool) and v > 0}


def _string_map(value: Any) -> Dict[str, str]:
    if not isinstance(value, dict):
        return {}
    return {str(k): str(v) for k, v in value.items() if isinstance(v, str) and v}


def _capture_calibration_probe_log(provider_id: int, event: Dict[str, Any]) -> None:
    """Persist a worker's ``calibration_probe_log`` event into the DB.

    Fired once per model per calibration attempt (see
    ``LogosBridgeClient._record_calibration_probe_log`` on the worker side).
    Keeps only the most recent row per (provider_id, model_name) via
    ``upsert_calibration_probe_log``'s ON CONFLICT — mirrors how
    ``persist_central_model_profile`` keeps one row per (provider_id,
    model_name).
    """
    model_name = str(event.get("model") or "").strip()
    if not model_name:
        return
    recorded_at = _parse_iso_datetime(event.get("timestamp"))
    details_raw = event.get("details")
    payload = json.loads(details_raw) if isinstance(details_raw, str) and details_raw else {}
    if not isinstance(payload, dict):
        return
    # Pop out before it goes into `summary` below — otherwise the (large,
    # deliberately un-truncated) raw log text would be duplicated into both
    # the dedicated `log_text` column and the JSONB summary blob.
    log_text = payload.pop("log_text", None)

    with DBManager() as db:
        db.upsert_calibration_probe_log(provider_id, model_name, recorded_at, payload, log_text)


def _require_root_access(logos_key: str) -> None:
    with DBManager() as db:
        require_logos_admin_key(logos_key, db)


def _logosnode_insecure_dev_mode_enabled() -> bool:
    raw = os.getenv("LOGOS_NODE_DEV_ALLOW_INSECURE_HTTP", "")
    return raw.strip().lower() in {"1", "true", "yes", "on"}


def _central_hf_token() -> str:
    return os.getenv("HF_TOKEN", "").strip()


def _is_tls_request(request: Request) -> bool:
    if _logosnode_insecure_dev_mode_enabled():
        return True
    if request.url.scheme == "https":
        return True
    forwarded = request.headers.get("x-forwarded-proto", "")
    return bool(request.client and is_trusted_proxy(request.client.host) and forwarded.strip().lower() == "https")


def _require_tls_request(request: Request) -> None:
    if not _is_tls_request(request):
        # Name what actually arrived. A worker that dials https:// and still
        # lands here was stripped of its TLS signal somewhere in the proxy
        # chain (an untrusted hop rewrites X-Forwarded-Proto to the plain
        # scheme of its own entrypoint), and without these two values the
        # rejection is indistinguishable from a genuinely cleartext caller.
        raise HTTPException(
            status_code=400,
            detail=(
                "TLS is required for logosnode auth/session endpoints "
                f"(request arrived with scheme={request.url.scheme!r}, "
                f"x-forwarded-proto={request.headers.get('x-forwarded-proto', '')!r}; "
                "if the caller used https, a reverse-proxy hop is dropping the "
                "forwarded headers)"
            ),
        )


def _build_logosnode_ws_url(request: Request, token: str) -> str:
    _require_tls_request(request)
    ws_scheme = "ws" if _logosnode_insecure_dev_mode_enabled() else "wss"
    host = request.headers.get("host", "")
    if not host:
        raise HTTPException(status_code=400, detail="Missing Host header for websocket URL generation")
    return f"{ws_scheme}://{host}/logosdb/providers/logosnode/session?token={token}"


def _is_tls_websocket(websocket: WebSocket) -> bool:
    if _logosnode_insecure_dev_mode_enabled():
        return True
    if websocket.url.scheme in {"wss", "https"}:
        return True
    forwarded = websocket.headers.get("x-forwarded-proto", "")
    return bool(
        websocket.client and is_trusted_proxy(websocket.client.host) and forwarded.strip().lower() in {"https", "wss"}
    )


@router.post("/logosdb/providers/logosnode/register", tags=["logosnode"])
async def logosnode_register(data: LogosNodeRegisterRequest):
    """
    Root-only provider bootstrap endpoint for LogosWorkerNode providers.
    """
    await asyncio.to_thread(_require_root_access, data.logos_key)

    provider_name = (data.provider_name or "").strip()
    if not provider_name:
        raise HTTPException(status_code=400, detail="provider_name is required")

    shared_key = secrets.token_urlsafe(48)
    with DBManager() as db:
        result, code = db.add_provider(
            logos_key=data.logos_key,
            provider_name=provider_name,
            base_url=(data.base_url or "").strip(),
            api_key=shared_key,
            auth_name="",
            auth_format="{}",
            provider_type="logosnode",
            # add_provider rejects a missing privacy_level outright, so omitting
            # it made this endpoint return 400 for every request. The caller
            # states the level (required and validated on the request model) —
            # assuming LOCAL here would hand the most trusted tier to any worker
            # that self-registers, rented hardware included.
            privacy_level=data.privacy_level,
        )

    if code != 200:
        return JSONResponse(status_code=code, content=result)

    provider_id = result.get("provider-id")

    # Create logosnode_provider_keys entry so deployment queries work
    try:
        with DBManager() as db:
            db.sync_logosnode_capabilities(provider_id, [])
    except Exception:
        logger.exception("Failed to create logosnode_provider_keys for provider %s", provider_name)

    return {
        "provider_id": provider_id,
        "provider_name": provider_name,
        "provider_type": "logosnode",
        "shared_key": shared_key,
    }


def _logosnode_provider_for_key(shared_key: str) -> Dict[str, Any]:
    with DBManager() as db:
        provider = db.get_logosnode_provider_by_api_key(shared_key)

    if not provider:
        raise HTTPException(status_code=404, detail="Provider not found for this API key")
    provider_type = _normalize_provider_type(provider.get("provider_type"))
    if provider_type != "logosnode":
        raise HTTPException(status_code=403, detail="Provider is not configured as logosnode")
    return provider


@router.post("/logosdb/providers/logosnode/auth", tags=["logosnode"])
async def logosnode_auth(data: LogosNodeAuthRequest, request: Request):
    """
    Authenticate a LogosWorkerNode by its API key.

    The server resolves the provider from the key. The worker never needs
    to know or send a provider_id.
    """
    _require_tls_request(request)
    provider = _logosnode_provider_for_key(data.shared_key)

    provider_id = provider["id"]
    worker_id = provider.get("name") or f"worker-{provider_id}"

    conflicting_session = await _main._logosnode_registry.get_conflicting_session(
        provider_id,
        worker_id,
        stale_after_seconds=_LOGOSNODE_STATS_STALE_AFTER_SECONDS,
    )
    if conflicting_session is not None:
        raise HTTPException(
            status_code=409,
            detail=(
                f"Worker '{conflicting_session.worker_id}' is already connected. " f"Stop the existing worker first."
            ),
        )
    token = await _main._logosnode_registry.issue_ticket(
        provider_id=provider_id,
        worker_id=worker_id,
        capabilities_models=data.capabilities_models,
        configured_models=data.configured_models or None,
        ttl_seconds=60,
    )
    return {
        "session_token": token,
        "ws_url": _build_logosnode_ws_url(request, token),
        "worker_id": worker_id,
        "expires_in_seconds": 60,
        "hf_token": _central_hf_token(),
    }


@router.post("/logosdb/providers/logosnode/model-profiles", tags=["logosnode"])
async def logosnode_model_profiles(data: LogosNodeModelProfilesRequest, request: Request):
    """Profiles a worker starts with, before it starts any lane."""
    _require_tls_request(request)
    provider = _logosnode_provider_for_key(data.shared_key)
    provider_id = int(provider["id"])

    def _load() -> Dict[str, Dict[str, Any]]:
        if data.calibration_key_hashes:
            profile_sync.update_reported_keys(
                provider_id, data.calibration_key_hashes, data.slice_gpu_counts, data.config_fingerprints
            )
        return profile_sync.load_effective_profiles(provider_id)

    profile_sync.write_cache.forget(provider_id)
    profiles = await asyncio.to_thread(_load)
    return {"profiles": profiles}


@router.post("/logosdb/providers/logosnode/calibration-reservation", tags=["logosnode"])
async def logosnode_calibration_reservation(data: LogosNodeCalibrationReservationRequest, request: Request):
    """Bar adoption for a model a worker is about to calibrate.

    Answers with the model's profile as of the reservation, so the worker
    probes from the revision Logos holds, and skips a model another node's
    calibration just reached. The key the worker sends is stored first, so a
    config edit still marks the profile stale.
    """
    _require_tls_request(request)
    provider_id = int(_logosnode_provider_for_key(data.shared_key)["id"])

    def _reserve() -> Dict[str, Dict[str, Any]]:
        with profile_sync.adoption_gate:
            if _main._logosnode_registry is not None:
                _main._logosnode_registry.reserve_calibration(provider_id, data.model_name)
            if data.calibration_key_hash:
                # Staleness is judged against the key Logos has on file.
                counts = {data.model_name: data.slice_gpu_count} if data.slice_gpu_count else None
                with DBManager() as db:
                    db.update_reported_calibration_keys(
                        provider_id, {data.model_name: data.calibration_key_hash}, counts
                    )
                    db.session.commit()
            return profile_sync.load_effective_profiles(provider_id, [data.model_name])

    return {"profiles": await asyncio.to_thread(_reserve)}


async def _maintenance_provider_id(data: LogosNodeMaintenanceRequest, request: Request) -> int:
    """The node a node manager's key belongs to. TLS is required because the key travels in the body."""
    _require_tls_request(request)
    provider = await asyncio.to_thread(_logosnode_provider_for_key, data.shared_key)
    return int(provider["id"])


@router.post("/logosdb/providers/logosnode/node-maintenance/admin/status", tags=["admin"])
async def logosnode_maintenance_admin_status(data: LogosKeyModel):
    """List node leases for an operator authenticated with a Logos admin key."""
    _require_root_access(data.logos_key)
    if _main._node_maintenance is None:
        raise HTTPException(status_code=503, detail="Node maintenance is unavailable")
    return {"node_maintenance": _main._node_maintenance.admin_status()}


@router.post("/logosdb/providers/logosnode/node-maintenance/admin/release", tags=["admin"])
async def logosnode_maintenance_admin_release(data: AdminReleaseNodeMaintenanceRequest):
    """Revoke the selected node lease using a Logos admin key."""
    _require_root_access(data.logos_key)
    from logos.routers.internal import release_node_maintenance

    return release_node_maintenance(data)


@router.post("/logosdb/providers/logosnode/node-maintenance/cordon", tags=["logosnode"])
async def logosnode_maintenance_cordon(data: LogosNodeMaintenanceRequest, request: Request):
    """Cordon the caller's node for the replacement of its container, or renew the cordon.

    ``status`` is ``granted`` or ``denied``. While another node is being replaced, or this one calibrates, the answer
    is ``denied`` with a ``reason`` and the caller asks again later. A granted answer says whether the node has
    ``drained``; the caller replaces the container only after it did, and gives the cordon back with ``release``.
    """
    provider_id = await _maintenance_provider_id(data, request)
    return _main._node_maintenance.request(provider_id, data.deployment_id)


@router.post("/logosdb/providers/logosnode/node-maintenance/status", tags=["logosnode"])
async def logosnode_maintenance_status(data: LogosNodeMaintenanceRequest, request: Request):
    """What the orchestrator sees of the caller's node: online, its session, whether it has drained.

    The caller uses it to see that the node reconnected after its container was replaced. The call renews the cordon
    when the deployment holds it.
    """
    provider_id = await _maintenance_provider_id(data, request)
    return _main._node_maintenance.status(provider_id, data.deployment_id)


@router.post("/logosdb/providers/logosnode/node-maintenance/release", tags=["logosnode"])
async def logosnode_maintenance_release(data: LogosNodeMaintenanceRequest, request: Request):
    """End the cordon of the caller's node. Repeating the call is harmless."""
    provider_id = await _maintenance_provider_id(data, request)
    return _main._node_maintenance.release(provider_id, data.deployment_id)


@router.post("/logosdb/providers/logosnode/node-maintenance/report", tags=["logosnode"])
async def logosnode_maintenance_report(data: LogosNodeDeploymentReport, request: Request):
    """Tell the Logos admins how a deployment of the caller's node ended.

    Answers ``accepted`` once the notification is stored at the application server. The notification is named by the
    node and the deployment, and the application server stores one notification per name, so a repeated report is
    harmless: it is answered ``accepted`` as well and adds no second inbox item. If the notification could not be
    delivered the answer is a 503, so the caller reports again within its hourly budget. Reports without a granted
    lease on this node, or beyond that budget, are dropped without a notification.
    """
    provider_id = await _maintenance_provider_id(data, request)
    if not _main._node_maintenance.accept_report(provider_id, data.deployment_id):
        return {"status": "dropped"}
    notification = deployment_notification(_main._node_maintenance.node_name(provider_id), data)
    event_key = f"deployment:{provider_id}:{data.deployment_id}"
    if not await emit_notification(**notification, event_key=event_key):
        raise HTTPException(status_code=503, detail="The notification could not be delivered")
    return {"status": "accepted"}


@router.websocket("/logosdb/providers/logosnode/session")
async def logosnode_session(websocket: WebSocket, token: str):
    if not _is_tls_websocket(websocket):
        await websocket.close(code=1008, reason="TLS required")
        return

    ticket = await _main._logosnode_registry.consume_ticket(token)
    if ticket is None:
        await websocket.close(code=1008, reason="Invalid or expired token")
        return

    await websocket.accept()
    try:
        session = await _main._logosnode_registry.attach_session(ticket, websocket)
    except LogosNodeSessionConflictError as exc:
        await websocket.close(code=1008, reason=str(exc))
        return
    _cancel_benchmarks_for_changed_session(ticket.provider_id, session.session_id)
    mlx_orders: asyncio.Task | None = None

    try:
        while True:
            payload = await websocket.receive_json()
            if not isinstance(payload, dict):
                continue
            msg_type = payload.get("type")
            if msg_type == "hello":
                await _main._logosnode_registry.on_hello(
                    provider_id=ticket.provider_id,
                    worker_id=str(payload.get("worker_id", "")).strip() or ticket.worker_id,
                    capabilities_models=(
                        payload.get("capabilities_models")
                        if isinstance(payload.get("capabilities_models"), list)
                        else None
                    ),
                    configured_models=(
                        payload.get("configured_models") if isinstance(payload.get("configured_models"), list) else None
                    ),
                    max_lanes=(
                        int(payload.get("max_lanes", 0)) if isinstance(payload.get("max_lanes"), (int, float)) else 0
                    ),
                    calibrating=(
                        bool(payload.get("calibrating")) if isinstance(payload.get("calibrating"), bool) else None
                    ),
                    actions=(payload.get("actions") if isinstance(payload.get("actions"), list) else None),
                    calibrating_model=(
                        payload["calibrating_model"] if isinstance(payload.get("calibrating_model"), str) else None
                    ),
                    pending_snapshots=(
                        payload["pending_snapshots"] if isinstance(payload.get("pending_snapshots"), list) else None
                    ),
                )
                profile_sync.schedule_push(
                    ticket.provider_id,
                    calibration_key_hashes=_string_map(payload.get("calibration_key_hashes")),
                    slice_gpu_counts=_int_map(payload.get("slice_gpu_counts")),
                    config_fingerprints=_string_map(payload.get("config_fingerprints")),
                )
                _schedule_node_config_push(ticket.provider_id)
                _schedule_node_settings_push(ticket.provider_id)
                if mlx_orders is None and UPDATE_MLX_ACTION in session.actions:
                    mlx_orders = asyncio.create_task(relay_mlx_orders(_main._logosnode_registry, ticket.provider_id))
            elif msg_type == "status":
                runtime = payload.get("runtime") if isinstance(payload.get("runtime"), dict) else {}
                await _main._logosnode_registry.update_runtime(
                    provider_id=ticket.provider_id,
                    runtime=runtime,
                    capabilities_models=(
                        payload.get("capabilities_models")
                        if isinstance(payload.get("capabilities_models"), list)
                        else None
                    ),
                    configured_models=(
                        payload.get("configured_models") if isinstance(payload.get("configured_models"), list) else None
                    ),
                    calibrating=(
                        bool(payload.get("calibrating")) if isinstance(payload.get("calibrating"), bool) else None
                    ),
                )
                await profile_sync.capture_status(ticket.provider_id, runtime)
                reported = _key_report_of(payload)
                if reported is not None:
                    # A live edit changed what the node knows about its calibrations; judge them by it.
                    profile_sync.schedule_push(ticket.provider_id, **reported)
            elif msg_type == "event":
                event = payload.get("event") if isinstance(payload.get("event"), dict) else {}
                await _main._logosnode_registry.append_event(
                    provider_id=ticket.provider_id,
                    event=event,
                    replay=bool(payload.get("replay", False)),
                )
                if event.get("event") == "calibration_probe_log":
                    try:
                        await asyncio.to_thread(_capture_calibration_probe_log, ticket.provider_id, event)
                    except Exception:
                        logger.debug(
                            "Failed to persist calibration probe log for provider %s",
                            _resolve_provider_name(ticket.provider_id),
                            exc_info=True,
                        )
                elif event.get("event") == "calibration_rejected":
                    await profile_sync.handle_calibration_rejected(ticket.provider_id, event)
            elif msg_type == "heartbeat":
                await _main._logosnode_registry.mark_heartbeat(ticket.provider_id)
            elif msg_type == "vllm_metrics":
                metrics_text = _validated_vllm_metrics_text(
                    payload.get("metrics_text", ""), provider_id=ticket.provider_id
                )
                if metrics_text is not None:
                    await _main._logosnode_registry.on_vllm_metrics(ticket.provider_id, metrics_text)
            elif msg_type == "command_result":
                await _main._logosnode_registry.on_command_result(ticket.provider_id, payload)
            elif msg_type == "stream_start":
                await _main._logosnode_registry.on_stream_start(ticket.provider_id, payload)
            elif msg_type == "stream_chunk":
                await _main._logosnode_registry.on_stream_chunk(ticket.provider_id, payload)
            elif msg_type == "stream_end":
                await _main._logosnode_registry.on_stream_end(ticket.provider_id, payload)
    except WebSocketDisconnect:
        pass
    finally:
        if mlx_orders is not None:
            mlx_orders.cancel()
            await asyncio.gather(mlx_orders, return_exceptions=True)
        await _main._logosnode_registry.detach_session(ticket.provider_id, websocket)
        current = _main._logosnode_registry.peek_runtime_snapshot(ticket.provider_id)
        _cancel_benchmarks_for_changed_session(
            ticket.provider_id,
            str(current["session_id"]) if current else None,
        )
        if current is None:
            profile_sync.forget_provider(ticket.provider_id)


@router.post("/logosdb/providers/logosnode/status", tags=["logosnode"])
async def logosnode_status(data: LogosNodeStatusRequest):
    await asyncio.to_thread(_require_root_access, data.logos_key)
    try:
        return await _main._logosnode_registry.get_runtime_snapshot(data.provider_id)
    except LogosNodeOfflineError as exc:
        return admin_error_response(503, str(exc))


@router.post("/logosdb/providers/logosnode/devices", tags=["logosnode"])
async def logosnode_devices(data: LogosNodeStatusRequest):
    await asyncio.to_thread(_require_root_access, data.logos_key)
    try:
        return {"devices": await _main._logosnode_registry.get_devices(data.provider_id)}
    except LogosNodeOfflineError as exc:
        return admin_error_response(503, str(exc))


@router.post("/logosdb/providers/logosnode/lanes", tags=["logosnode"])
async def logosnode_lanes(data: LogosNodeStatusRequest):
    await asyncio.to_thread(_require_root_access, data.logos_key)
    try:
        return {"lanes": await _main._logosnode_registry.get_lanes(data.provider_id)}
    except LogosNodeOfflineError as exc:
        return admin_error_response(503, str(exc))


@router.post("/logosdb/providers/logosnode/lanes/apply", tags=["logosnode"])
async def logosnode_apply_lanes(data: LogosNodeApplyLanesRequest):
    await asyncio.to_thread(_require_root_access, data.logos_key)
    return await _dispatch_logosnode_command(
        provider_id=data.provider_id,
        action="apply_lanes",
        params={"lanes": data.lanes},
    )


@router.post("/logosdb/providers/logosnode/lanes/sleep", tags=["logosnode"])
async def logosnode_sleep_lane(data: LogosNodeSleepLaneRequest):
    await asyncio.to_thread(_require_root_access, data.logos_key)
    return await _dispatch_logosnode_command(
        provider_id=data.provider_id,
        action="sleep_lane",
        params={"lane_id": data.lane_id, "level": data.level, "mode": data.mode},
    )


@router.post("/logosdb/providers/logosnode/lanes/wake", tags=["logosnode"])
async def logosnode_wake_lane(data: LogosNodeWakeLaneRequest):
    await asyncio.to_thread(_require_root_access, data.logos_key)
    return await _dispatch_logosnode_command(
        provider_id=data.provider_id,
        action="wake_lane",
        params={"lane_id": data.lane_id},
    )


@router.post("/logosdb/providers/logosnode/lanes/delete", tags=["logosnode"])
async def logosnode_delete_lane(data: LogosNodeDeleteLaneRequest):
    await asyncio.to_thread(_require_root_access, data.logos_key)
    attempt = None
    if _main._capacity_planner is not None:
        # An operator unloads on purpose: a locked lane must not come back.
        try:
            attempt = await _main._capacity_planner.forget_restored_lane(data.provider_id, data.lane_id)
        except RestoreRecordError as exc:
            return admin_error_response(503, str(exc))
    dispatched = []
    planner = _main._capacity_planner
    try:
        result = await _dispatch_logosnode_command(
            provider_id=data.provider_id,
            action="delete_lane",
            params={"lane_id": data.lane_id},
            on_dispatched=dispatched.append,
        )
    except BaseException:
        # Cancelled before an answer: settle the attempt all the same, or the
        # live lane would stay out of the restore records.
        if planner is not None and attempt is not None:
            await asyncio.shield(
                planner.settle_unload_attempt(
                    data.provider_id, data.lane_id, attempt, dispatched[0] if dispatched else None
                )
            )
        raise
    # Not unloaded, or not known yet: one never sent records the lane again,
    # a sent one is decided by its answer, also a late one.
    if planner is not None and attempt is not None and getattr(result, "status_code", 200) >= 400:
        await planner.settle_unload_attempt(
            data.provider_id, data.lane_id, attempt, dispatched[0] if dispatched else None
        )
    return result


@router.post("/logosdb/providers/logosnode/lanes/reconfigure", tags=["logosnode"])
async def logosnode_reconfigure_lane(data: LogosNodeReconfigureLaneRequest):
    await asyncio.to_thread(_require_root_access, data.logos_key)
    return await _dispatch_logosnode_command(
        provider_id=data.provider_id,
        action="reconfigure_lane",
        params={"lane_id": data.lane_id, "updates": data.updates},
    )


@router.post("/logosdb/providers/logosnode/calibrate_uncalibrated", tags=["logosnode"])
async def logosnode_calibrate_uncalibrated(data: LogosNodeStatusRequest):
    """Kick off a worker-driven calibration session immediately.

    The worker picks which uncalibrated models to run and walks them one at
    a time, emitting ``calibration_*`` events as each completes. The server
    no longer chooses models or polls status — the response just confirms
    the session was started and reports which models the worker will see
    as uncalibrated right now.
    """
    await asyncio.to_thread(_require_root_access, data.logos_key)
    snap = _main._logosnode_registry.peek_runtime_snapshot(data.provider_id)
    if snap is None:
        return admin_error_response(503, "Worker not connected")
    if not snap.get("first_status_received"):
        return admin_error_response(503, "Worker has not sent its first status yet")
    models = _find_uncalibrated_models_on_provider(data.provider_id)
    if not models:
        return {
            "message": "No uncalibrated models on this worker",
            "count": 0,
            "models": [],
        }
    sleep_level = (
        _main._calibration_orchestrator._config.sleep_level if _main._calibration_orchestrator is not None else 1
    )
    pname = _resolve_provider_name(data.provider_id)
    try:
        await _main._logosnode_registry.send_command(
            data.provider_id,
            "start_calibration_session",
            params={"sleep_level": sleep_level},
            timeout_seconds=30,
        )
    except LogosNodeOfflineError as exc:
        logger.warning("Admin calibrate-uncalibrated: provider=%s offline: %s", pname, exc)
        return admin_error_response(503, "Worker not connected")
    except LogosNodeCommandError as exc:
        logger.warning(
            "Admin calibrate-uncalibrated: start_calibration_session refused on provider=%s: %s",
            pname,
            exc,
        )
        return admin_error_response(409, str(exc))
    logger.info(
        "Admin calibrate-uncalibrated: session started on provider=%s (%d candidate model(s))",
        pname,
        len(models),
    )
    return {
        "message": f"Calibration session started on {pname} ({len(models)} candidate model(s))",
        "count": len(models),
        "models": models,
    }


@router.post("/logosdb/providers/logosnode/stop_calibration", tags=["logosnode"])
async def logosnode_stop_calibration(data: LogosNodeStatusRequest):
    """Cancel a worker's in-progress calibration session, if any.

    The worker owns the teardown via cancel_event; nothing partial is
    written for the model in progress — it's just left uncalibrated for
    a later session.
    """
    await asyncio.to_thread(_require_root_access, data.logos_key)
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
        logger.warning("Admin stop-calibration: provider=%s offline: %s", pname, exc)
        return admin_error_response(503, "Worker not connected")
    except LogosNodeCommandError as exc:
        logger.warning(
            "Admin stop-calibration: stop_calibration_session failed on provider=%s: %s",
            pname,
            exc,
        )
        return admin_error_response(409, str(exc))
    was_active = bool(result.get("was_active", False))
    current_model = result.get("current_model")
    logger.info(
        "Admin stop-calibration: provider=%s was_active=%s current_model=%s",
        pname,
        was_active,
        current_model or "<none>",
    )
    return JSONResponse(
        content={
            "message": (
                f"Calibration session on {pname} cancelled (was calibrating {current_model})"
                if was_active
                else f"No calibration session was running on {pname}"
            ),
            "was_active": was_active,
            "current_model": current_model,
        }
    )


def clear_unsupported_in_db(provider_id: int, model_name: str, only_reason: str | None = None) -> int | None:
    """Drop a node's stored unsupported verdict for one model; None when there is none (or not of ``only_reason``)."""
    with DBManager() as db:
        revision = db.clear_calibration_unsupported(provider_id, model_name, only_reason)
        db.session.commit()
        return revision


async def clear_unsupported_verdict(provider_id: int, model_name: str) -> int | None:
    """Drop a node's unsupported verdict for one model and send the node the cleared profile.

    Returns the new sync_revision, or None when the model is not marked unsupported there.
    """
    revision = await asyncio.to_thread(clear_unsupported_in_db, provider_id, model_name)
    if revision is None:
        return None
    profile_sync.write_cache.forget(provider_id, model_name)
    await profile_sync.push_profiles(provider_id, [model_name])
    return revision


@router.post("/logosdb/providers/logosnode/model-profiles/clear-unsupported", tags=["logosnode"])
async def logosnode_clear_unsupported(data: LogosNodeClearUnsupportedRequest):
    """Let calibration retry a model a node marked permanently unsupported."""
    await asyncio.to_thread(_require_root_access, data.logos_key)
    revision = await clear_unsupported_verdict(data.provider_id, data.model_name)
    if revision is None:
        return admin_error_response(404, f"{data.model_name} is not marked unsupported on provider {data.provider_id}")
    return {"provider_id": data.provider_id, "model_name": data.model_name, "sync_revision": revision}


@router.post("/logosdb/providers/logosnode/model-calibrations/invalidate", tags=["logosnode"])
async def logosnode_invalidate_calibration(data: LogosNodeInvalidateCalibrationRequest):
    """Stop trusting a calibration; nodes using it re-calibrate the model."""
    await asyncio.to_thread(_require_root_access, data.logos_key)

    def _invalidate() -> list[tuple[int, str]]:
        with DBManager() as db:
            affected = db.invalidate_model_calibration(data.calibration_id, data.reason)
            db.session.commit()
            return affected

    affected = await asyncio.to_thread(_invalidate)
    by_provider: Dict[int, list[str]] = {}
    for provider_id, model_name in affected:
        profile_sync.write_cache.forget(provider_id, model_name)
        by_provider.setdefault(provider_id, []).append(model_name)
    for provider_id, model_names in by_provider.items():
        await profile_sync.push_profiles(provider_id, model_names)
    return {
        "calibration_id": data.calibration_id,
        "affected": [{"provider_id": pid, "model_name": name} for pid, name in affected],
    }


@router.post("/logosdb/providers/logosnode/calibration-sharing", tags=["logosnode"])
async def logosnode_calibration_sharing(data: LogosKeyModel):
    """Whether nodes may adopt each other's calibrations; changes nothing."""
    await asyncio.to_thread(_require_root_access, data.logos_key)
    return {"shared_profiles": shared_profiles_enabled()}


@router.post("/logosdb/providers/logosnode/model-profiles/reset", tags=["logosnode"])
async def logosnode_reset_profiles(data: LogosNodeResetProfilesRequest):
    """Empty a node's profiles so its next calibration measures from scratch.

    A connected worker adopts the empty profiles at once; echoes of its old
    state carry an outdated revision and are rejected.
    """
    await asyncio.to_thread(_require_root_access, data.logos_key)

    def _reset() -> list[str]:
        with DBManager() as db:
            reset = db.reset_model_profiles(data.provider_id, data.model_names)
            db.session.commit()
            return reset

    reset = await asyncio.to_thread(_reset)
    for model_name in reset:
        profile_sync.write_cache.forget(data.provider_id, model_name)
        profile_sync.recorded_calibrations.pop((data.provider_id, model_name), None)
    if reset:
        await profile_sync.push_profiles(data.provider_id, reset)
    return {"provider_id": data.provider_id, "reset": reset, "shared_profiles": shared_profiles_enabled()}


def _load_node_config(provider_id: int) -> Dict[str, Any] | None:
    """The stored configuration of a node, or None when the node is unknown."""
    with DBManager() as db:
        if db.get_provider(provider_id) is None:
            return None
        return db.get_node_config(provider_id)


def _load_node_settings(provider_id: int) -> Dict[str, Any] | None:
    """The stored settings of a node, or None when the node is unknown."""
    with DBManager() as db:
        if db.get_provider(provider_id) is None:
            return None
        return db.get_node_settings(provider_id)


def _require_admin_user(logos_key: str) -> int:
    """The id of the Logos admin the key belongs to."""
    with DBManager() as db:
        require_logos_admin_key(logos_key, db)
        return int(db.get_user_by_api_key(logos_key)["id"])


async def _push_stored(provider_id: int, action: str, load: Any, what: str) -> Dict[str, Any] | None:
    """Send a node's stored ``what`` to a worker that applies it; the worker's answer, None without one."""
    if not _main._logosnode_registry.supports_action(provider_id, action):
        return None
    try:
        params = await asyncio.to_thread(load, provider_id)
        result = await _main._logosnode_registry.send_command(provider_id, action, params=params, timeout_seconds=30)
        return result if isinstance(result, dict) else None
    except Exception:
        # The worker keeps what it has until the next push.
        logger.warning(
            "Failed to push node %s to provider %s", what, _resolve_provider_name(provider_id), exc_info=True
        )
        return None


async def _push_node_config(provider_id: int) -> Dict[str, Any] | None:
    return await _push_stored(provider_id, SYNC_NODE_CONFIG_ACTION, _load_node_config, "config")


async def _push_node_settings(provider_id: int) -> Dict[str, Any] | None:
    return await _push_stored(provider_id, SYNC_NODE_SETTINGS_ACTION, _load_node_settings, "settings")


def _schedule_push(push: Any, provider_id: int) -> None:
    """Push in the background: the worker's answer arrives on the caller's socket."""
    task = asyncio.create_task(push(provider_id))
    _main._background_tasks.add(task)
    task.add_done_callback(_main._background_tasks.discard)


def _schedule_node_config_push(provider_id: int) -> None:
    _schedule_push(_push_node_config, provider_id)


def _schedule_node_settings_push(provider_id: int) -> None:
    _schedule_push(_push_node_settings, provider_id)


async def _worker_refusal(provider_id: int, rows: list[Dict[str, Any]]) -> JSONResponse | None:
    """An error response when the connected worker would not accept ``rows``."""
    registry = _main._logosnode_registry
    if registry.peek_runtime_snapshot(provider_id) is None:
        return admin_error_response(503, "Worker not connected")
    if not registry.supports_action(provider_id, VALIDATE_NODE_CONFIG_ACTION):
        return admin_error_response(409, "The worker is too old to validate a configuration; update it first")
    try:
        await registry.send_command(
            provider_id, VALIDATE_NODE_CONFIG_ACTION, params={"entries": rows}, timeout_seconds=30
        )
    except LogosNodeOfflineError:
        return admin_error_response(503, "Worker not connected")
    except LogosNodeCommandRejectedError as exc:
        # The worker lists its problems one by one; an older one only sends them joined.
        problems = exc.errors or str(exc).split("; ")
        return admin_error_response(
            400, "; ".join(problems), error_items(problems, [row["model_name"] for row in rows])
        )
    except LogosNodeCommandError as exc:
        return admin_error_response(502, f"The worker could not validate the configuration: {exc}")
    return None


@router.post("/logosdb/providers/logosnode/node-config", tags=["logosnode"])
async def logosnode_node_config(data: LogosNodeConfigRequest, request: Request):
    """The configuration a worker starts with, before it starts any lane."""
    _require_tls_request(request)
    provider_id = int((await asyncio.to_thread(_logosnode_provider_for_key, data.shared_key))["id"])
    return await asyncio.to_thread(_load_node_config, provider_id)


@router.post("/logosdb/providers/logosnode/node-config/import", tags=["logosnode"])
async def logosnode_node_config_import(data: LogosNodeConfigImportRequest, request: Request):
    """Store a worker's YAML models once; later calls change nothing.

    Stored as given, so calibration keys stay valid. Differences between a
    model's capability and overrides are only reported.
    """
    _require_tls_request(request)
    provider_id = int((await asyncio.to_thread(_logosnode_provider_for_key, data.shared_key))["id"])
    errors = name_errors(data.entries)
    if errors:
        return admin_error_response(400, "; ".join(errors))
    rows = [{**entry.model_dump(), "model_name": entry.model_name.strip()} for entry in data.entries]

    approved: list[dict[str, Any]] = []

    def _import() -> bool:
        with DBManager() as db:
            # Like a save: the states of this node and of the nodes that share its models are locked first, in
            # provider order, so the approval another worker holds is the current one while the rows are stored.
            models = sorted({row["model_name"] for row in rows})
            if models:
                db.lock_node_config_states(provider_id, models)
            if not db.claim_yaml_import(provider_id):
                db.session.rollback()
                return False
            stored = copy.deepcopy(rows)
            # A model another worker runs with an approved commit takes the approval over, as on a save: the
            # approval belongs to the model, and calibration of the new worker must not stop for it again.
            _carry_remote_code(provider_id, stored, [], db)
            db.replace_node_config(provider_id, stored, 0, None, "yaml_import")
            db.session.commit()
            approved[:] = [
                row
                for row, original in zip(stored, rows)
                if remote_code.entry_allows_remote_code(row) and not remote_code.entry_allows_remote_code(original)
            ]
            return True

    imported = await asyncio.to_thread(_import)
    if imported and approved:
        await _approve_remote_code(provider_id, approved)
    warnings = conflict_warnings(data.entries) if imported else []
    for warning in warnings:
        logger.warning("Node config import for provider %s: %s", provider_id, warning)
    return {"imported": imported, "warnings": warnings}


@router.post("/logosdb/providers/logosnode/node-settings", tags=["logosnode"])
async def logosnode_node_settings(data: LogosNodeConfigRequest, request: Request):
    """The node-wide settings a worker starts with."""
    _require_tls_request(request)
    provider_id = int((await asyncio.to_thread(_logosnode_provider_for_key, data.shared_key))["id"])
    return await asyncio.to_thread(_load_node_settings, provider_id)


@router.post("/logosdb/providers/logosnode/node-settings/import", tags=["logosnode"])
async def logosnode_node_settings_import(data: LogosNodeSettingsImportRequest, request: Request):
    """Store a worker's YAML settings once; later calls change nothing.

    Kept as given: a value the checks would refuse today must not keep an
    existing node from starting.
    """
    _require_tls_request(request)
    provider_id = int((await asyncio.to_thread(_logosnode_provider_for_key, data.shared_key))["id"])
    known = {
        key: value
        for key, value in data.settings.items()
        if key in SETTING_KEYS and len(json.dumps(value, default=str)) <= _MAX_SETTING_BYTES
    }
    dropped = sorted(set(data.settings) - set(known))
    if dropped:
        logger.warning("Node settings import of provider %s ignored: %s", provider_id, ", ".join(dropped))
    invalid = settings_errors(known)
    if invalid:
        logger.warning("Node settings imported as given although the checks refuse them: %s", "; ".join(invalid))

    def _import() -> bool:
        with DBManager() as db:
            if not db.claim_settings_import(provider_id):
                db.session.rollback()
                return False
            db.replace_node_settings(provider_id, known, 0, None)
            db.session.commit()
            return True

    return {"imported": await asyncio.to_thread(_import)}


@router.post("/logosdb/providers/logosnode/node-config/get", tags=["logosnode"])
async def logosnode_node_config_get(data: LogosNodeConfigGetRequest):
    """A node's configured models and revision."""
    await asyncio.to_thread(_require_root_access, data.logos_key)
    config = await asyncio.to_thread(_load_node_config, data.provider_id)
    if config is None:
        return admin_error_response(404, f"Provider {data.provider_id} not found")
    return {"provider_id": data.provider_id, **config}


def _stored_author(db: DBManager, user_id: int | None) -> int | None:
    """The admin to store as author; one the database does not know is stored as none."""
    return user_id if user_id is not None and db.user_exists(user_id) else None


async def _replace_stored(provider_id: int, write: Any, current_revision: Any) -> tuple[str, int]:
    """Run one revision-checked write in a transaction.

    ``write`` returns the new revision, or None when the one the admin edited is
    stale; ``current_revision`` then reads the revision that is stored. The outcome
    is "missing", "stale" or "saved", with the revision that applies to it.
    """

    def _run() -> tuple[str, int]:
        with DBManager() as db:
            if db.get_provider(provider_id) is None:
                return "missing", 0
            revision = write(db)
            if revision is None:
                db.session.rollback()
                return "stale", current_revision(db)
            db.session.commit()
            return "saved", revision

    return await asyncio.to_thread(_run)


def _carry_remote_code(
    provider_id: int, rows: list[dict[str, Any]], previous: list[dict[str, Any]], db: DBManager | None = None
) -> dict[str, str | None]:
    """Make the saved rows agree with the approval the other workers hold; returns the approvals that were withdrawn.

    The result maps a model to the commit whose approval the admin removed or replaced. A model without the flag
    that another worker runs with it takes the approved commit over: the approval belongs to the model.
    """
    before = {entry["model_name"]: entry for entry in previous if remote_code.entry_allows_remote_code(entry)}
    withdrawn: dict[str, str | None] = {}
    for row in rows:
        old = before.get(row["model_name"])
        if old is not None and (
            not remote_code.entry_allows_remote_code(row)
            or remote_code.pinned_commit(row) != remote_code.pinned_commit(old)
        ):
            withdrawn[row["model_name"]] = remote_code.pinned_commit(old)
    wanting = [
        row for row in rows if row["model_name"] not in withdrawn and not remote_code.entry_allows_remote_code(row)
    ]
    if wanting:
        names = [row["model_name"] for row in wanting]
        if db is None:
            with DBManager() as own:
                elsewhere = own.other_node_entries(names, provider_id)
        else:
            elsewhere = db.other_node_entries(names, provider_id)
        approved = {
            entry["model_name"]: commit
            for entry in elsewhere
            if remote_code.entry_allows_remote_code(entry) and (commit := remote_code.pinned_commit(entry))
        }
        for index, row in enumerate(rows):
            if row["model_name"] in approved:
                rows[index] = remote_code.with_remote_code(row, True, approved[row["model_name"]]) or row
    return withdrawn


def _remote_code_spread(
    db: DBManager,
    provider_id: int,
    rows: list[dict[str, Any]],
    withdrawn: dict[str, str | None],
    updated_by: int | None,
) -> dict[int, list[dict[str, Any]]]:
    """Give the other workers the approval of each model the admin allowed or withdrew on this one.

    Runs in the transaction of the save, after the configuration states of every node involved are locked, so the
    rows it reads and rewrites are the ones that are current. Returns the rewritten rows per node.
    """
    allowed = {
        row["model_name"]: commit
        for row in rows
        if remote_code.entry_allows_remote_code(row) and (commit := remote_code.pinned_commit(row))
    }
    models = sorted(set(allowed) | set(withdrawn))
    if not models:
        return {}
    updates: list[dict[str, Any]] = []
    for entry in db.other_node_entries(models, provider_id):
        model = entry["model_name"]
        current = entry
        if model in withdrawn:
            current = remote_code.with_remote_code(current, False, withdrawn[model]) or current
        if model in allowed:
            moved_from = withdrawn.get(model) if remote_code.pinned_commit(entry) == withdrawn.get(model) else None
            current = remote_code.with_remote_code(current, True, allowed[model], moved_from) or current
        if current is not entry:
            updates.append(current)
    touched = db.update_node_entries(updates, _stored_author(db, updated_by))
    return {pid: [u for u in updates if u["provider_id"] == pid] for pid in touched}


async def _approve_remote_code(provider_id: int, rows: list[dict[str, Any]]) -> None:
    """Lift the verdict of each model whose own configuration now allows custom code, and close its notification."""
    for row in rows:
        if not remote_code.entry_allows_remote_code(row):
            continue
        model = row["model_name"]
        revision = await asyncio.to_thread(clear_unsupported_in_db, provider_id, model, remote_code.REASON)
        if revision is not None:
            profile_sync.write_cache.forget(provider_id, model)
            await profile_sync.push_profiles(provider_id, [model])
        await resolve_notifications("trust_remote_code_required", {"model": model, "provider_id": provider_id})


async def save_node_config(
    provider_id: int,
    entries: list[Any],
    expected_revision: int,
    updated_by: int | None,
    source: str = "ui",
) -> Dict[str, Any] | JSONResponse:
    """Check and store a node's whole model list; the one path of every caller.

    expected_revision is the revision the admin edited; another save in the
    meantime answers 409 with the current one. The connected worker checks the
    models first, so nothing it would refuse at a lane start is stored.
    """
    errors = entry_errors(entries)
    if errors:
        return admin_error_response(
            400, "; ".join(errors), error_items(errors, [entry.model_name.strip() or "<blank>" for entry in entries])
        )
    rows = [{**entry.model_dump(), "model_name": entry.model_name.strip()} for entry in entries]
    stored = await asyncio.to_thread(_load_node_config, provider_id)
    if stored is None:
        return admin_error_response(404, f"Provider {provider_id} not found")
    previous = stored["entries"]
    old_entries = {entry["model_name"]: entry for entry in previous}
    # Only what this save changes is held to the pin: a configuration stored before the rule must stay editable.
    pin_problems = [
        (row["model_name"], error)
        for row in rows
        if remote_code.arguments_changed(row, old_entries.get(row["model_name"]))
        for error in remote_code.pin_errors(row)
    ]
    if pin_problems:
        messages = [f"{model}: extra_args: {error}" for model, error in pin_problems]
        return admin_error_response(400, "; ".join(messages), error_items(messages, [m for m, _ in pin_problems]))
    withdrawn: dict[str, str | None] = {}
    submitted: list[dict[str, Any]] = []
    if rows:
        rows = keep_stored_number_forms(rows, previous)
        # Kept before the inheritance: under the locks it is recomputed from what the admin sent, not from rows
        # that already hold an approval copied from another worker.
        submitted = copy.deepcopy(rows)
        withdrawn = await asyncio.to_thread(_carry_remote_code, provider_id, rows, previous)
        refusal = await _worker_refusal(provider_id, rows)
        if refusal is not None:
            return refusal

    spread: dict[int, list[dict[str, Any]]] = {}

    def _write(db: DBManager) -> int | None:
        # One transaction for this node and the nodes that share its models, locked in provider order first: an
        # older save cannot resume later and give the approval back that a newer one has taken away.
        models = sorted({row["model_name"] for row in rows} | set(withdrawn))
        if models:
            db.lock_node_config_states(provider_id, models)
        revision = db.replace_node_config(provider_id, rows, expected_revision, _stored_author(db, updated_by), source)
        if revision is None or not models:
            return revision
        # What the other workers hold may have changed while the save was prepared: then it is not the save
        # that was checked, and the admin looks at the current state again.
        carried = copy.deepcopy(submitted)
        if _carry_remote_code(provider_id, carried, previous, db) != withdrawn or carried != rows:
            return None
        spread.update(_remote_code_spread(db, provider_id, rows, withdrawn, updated_by))
        return revision

    outcome, revision = await _replace_stored(
        provider_id, _write, lambda db: db.get_node_config(provider_id)["revision"]
    )
    if outcome == "missing":
        return admin_error_response(404, f"Provider {provider_id} not found")
    if outcome == "stale":
        return admin_error_response(409, f"Configuration changed meanwhile (revision {revision}); reload it")
    await _push_node_config(provider_id)
    approved = [
        row
        for row in rows
        if remote_code.entry_allows_remote_code(row)
        and remote_code.approval_changed(row, old_entries.get(row["model_name"]))
    ]
    await _approve_remote_code(provider_id, approved)
    for other, changed in spread.items():
        await _push_node_config(other)
        await _approve_remote_code(other, changed)
    for model in withdrawn:
        # The admin decided about the commit: the notice of a newer one is done for every admin.
        await resolve_notifications("trust_remote_code_update", {"model": model})
    for model in sorted(set(old_entries) - {row["model_name"] for row in rows}):
        # A model that left this worker's list no longer waits for an approval here.
        await resolve_notifications("trust_remote_code_required", {"model": model, "provider_id": provider_id})
    return {"provider_id": provider_id, "config_revision": revision}


async def save_node_settings(
    provider_id: int, settings: Dict[str, Any], expected_revision: int, updated_by: int | None
) -> Dict[str, Any] | JSONResponse:
    """Check and store a node's settings; expected_revision is the one the admin edited.

    Only a value that differs from the stored one is checked: a value imported
    from config.yml as given must not keep the admin from changing another one.
    The comparison is made only when the stored revision is the one the admin
    edited; otherwise every value is checked and the write itself answers 409.
    The answer says which settings need a restart of the worker, once it applied them.
    """
    stored = await asyncio.to_thread(_load_node_settings, provider_id)
    if stored is None:
        return admin_error_response(404, f"Provider {provider_id} not found")
    kept = stored["settings"] if stored["revision"] == expected_revision else {}
    changed = {key: value for key, value in settings.items() if key not in kept or kept[key] != value}
    errors = settings_errors(changed)
    if errors:
        return admin_error_response(400, "; ".join(errors), settings_error_items(errors))

    outcome, revision = await _replace_stored(
        provider_id,
        lambda db: db.replace_node_settings(provider_id, settings, expected_revision, _stored_author(db, updated_by)),
        lambda db: db.get_node_settings(provider_id)["revision"],
    )
    if outcome == "missing":
        return admin_error_response(404, f"Provider {provider_id} not found")
    if outcome == "stale":
        return admin_error_response(409, f"Settings changed meanwhile (revision {revision}); reload them")
    pushed = await _push_node_settings(provider_id)
    restart = (pushed or {}).get("restart_needed")
    return {
        "provider_id": provider_id,
        "settings_revision": revision,
        # False: the worker is offline or too old; it takes the settings when it connects.
        "applied": bool(pushed and pushed.get("applied")),
        "deferred": bool(pushed and pushed.get("deferred")),
        "restart_needed": [str(key) for key in restart] if isinstance(restart, list) else [],
    }


@router.post("/logosdb/providers/logosnode/node-config/replace", tags=["logosnode"])
async def logosnode_node_config_replace(data: LogosNodeConfigReplaceRequest):
    """Replace a node's configured models (root key); see save_node_config."""
    admin_id = await asyncio.to_thread(_require_admin_user, data.logos_key)
    return await save_node_config(data.provider_id, data.entries, data.expected_revision, admin_id)
