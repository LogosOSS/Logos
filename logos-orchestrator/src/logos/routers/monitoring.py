"""Monitoring endpoints: liveness probe and Prometheus metrics."""

import hmac
import logging
import os

from fastapi import APIRouter, HTTPException, Request
from fastapi.responses import JSONResponse

import logos.main as _main
from logos.dbutils.dbmanager import DBManager
from logos.logosnode_snapshot import _logosnode_snapshot_is_connected
from logos.main import _PROMETHEUS_API_KEY
from logos.monitoring.cloud_health import fetch_cloud_provider_health
from logos.monitoring.prometheus_metrics import metrics_response as _prometheus_metrics_response
from logos.monitoring.prometheus_metrics import update_cloud_provider_metrics
from logos.responses import get_client_ip

logger = logging.getLogger("LogosLogger")

router = APIRouter()


@router.get("/health", tags=["monitoring"])
async def health(request: Request):
    """Report overall health plus a breakdown of what is serveable.

    ``local_models`` is UP when a live (non-stale heartbeat) local worker
    declares at least one capable model.

    ``cloud_models`` reflects whether cloud providers actually answer, as the
    inference gateway observes it from real relays and from probes of idle
    providers (see ``logos.monitoring.cloud_health``): UP when no configured
    cloud provider is down, DEGRADED when some are, DOWN when all are or when
    the gateway's state cannot be read. It is DOWN as well when no cloud
    deployment is configured, which ``detail`` makes explicit.

    The answer is 200 with ``status`` UP only when local is UP and configured
    cloud providers are UP. Otherwise it is 503, with ``status`` DEGRADED
    while something still serves and DOWN when nothing does, so external
    monitors see a failing cloud transport as well as an offline worker.

    This endpoint stays a lean liveness signal: it is public (its own Traefik
    router on the secure entrypoint, and liveness probes call it), so it
    includes the build version but omits the model catalogue, provider
    names and errors. The per-model view applications need lives on the
    secret-gated /internal/model_health endpoint instead.

    It is also reachable without any credential, and every call runs the
    database query and the gateway call below, so it is rate limited per
    source IP — generous enough for monitoring probes, bounded against anyone
    else.
    """
    # Local import: see the matching comment in logos.auth.authenticate_api_key
    # for why logos.rate_limiter must not be imported at module scope here.
    from logos.rate_limiter import PUBLIC_ENDPOINT_RPM, enforce_ip_rate_limit

    enforce_ip_rate_limit(get_client_ip(request), "health", PUBLIC_ENDPOINT_RPM)

    local_ok = False
    cloud_configured = False
    try:
        with DBManager() as db:
            inventory = db.list_local_providers()
            deployments = db.get_all_deployments()
        worker_ids: set[int] = set()
        for provider in inventory:
            provider_id = int(provider.get("provider_id") or 0)
            if provider_id <= 0:
                continue
            worker_ids.add(provider_id)
            snapshot = _main._logosnode_registry.peek_runtime_snapshot(provider_id)
            if not _logosnode_snapshot_is_connected(snapshot):
                continue
            # Local is serveable if an online worker declares at least one capable model.
            if snapshot.get("capabilities_models"):
                local_ok = True
        # Cloud is configured if any deployment lives outside the local
        # provider inventory — by type alone this would miscount legacy local
        # worker types (node, ...) as cloud.
        cloud_configured = any(int(d.get("provider_id") or 0) not in worker_ids for d in deployments)
    except Exception:
        logger.exception("Health check failed to evaluate provider state")
        local_ok = False
        cloud_configured = False

    payload = {"local_models": "UP" if local_ok else "DOWN"}
    details = [] if local_ok else ["No local provider with a capable model is online."]
    if not cloud_configured:
        cloud = "DOWN"
        if not local_ok:
            details.append("No cloud models are configured.")
    else:
        providers = await fetch_cloud_provider_health()
        if providers is None:
            cloud = "DOWN"
            details.append("Cloud provider health is unavailable.")
        else:
            down = sum(1 for provider in providers if provider.down)
            payload["cloud_providers_total"] = len(providers)
            payload["cloud_providers_down"] = down
            if down == 0:
                cloud = "UP"
                if not local_ok:
                    details.append("Cloud models may still be served.")
            elif down < len(providers):
                cloud = "DEGRADED"
                details.append("Some cloud providers are failing.")
            else:
                cloud = "DOWN"
                details.append("Every cloud provider is failing.")
    payload["cloud_models"] = cloud

    healthy = local_ok and (cloud == "UP" or not cloud_configured)
    serving = local_ok or cloud in ("UP", "DEGRADED")
    payload = {"status": "UP" if healthy else "DEGRADED" if serving else "DOWN", **payload}
    if version := os.getenv("LOGOS_VERSION"):
        payload["version"] = version
    if details:
        payload["detail"] = " ".join(details)
    return JSONResponse(status_code=200 if healthy else 503, content=payload)


@router.get("/metrics", tags=["monitoring"])
async def prometheus_metrics(request: Request):
    """Prometheus metrics endpoint. Requires PROMETHEUS_API_KEY env var to be set.
    Pass the key via `Authorization: Bearer <key>` header."""
    if not _PROMETHEUS_API_KEY:
        raise HTTPException(
            status_code=403,
            detail="Metrics endpoint disabled (PROMETHEUS_API_KEY not configured)",
        )
    auth = request.headers.get("authorization", "")
    token = auth.removeprefix("Bearer ").strip() if auth.lower().startswith("bearer ") else auth.strip()
    if not hmac.compare_digest(token.encode("utf-8"), _PROMETHEUS_API_KEY.encode("utf-8")):
        raise HTTPException(status_code=401, detail="Invalid or missing metrics API key")
    update_cloud_provider_metrics(await fetch_cloud_provider_health())
    body, content_type = _prometheus_metrics_response()
    from starlette.responses import Response

    return Response(content=body, media_type=content_type)
