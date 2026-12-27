from __future__ import annotations

import datetime
import json
from types import SimpleNamespace
from typing import ClassVar
from unittest.mock import MagicMock

import pytest
from fastapi import HTTPException

import logos as main
from logos.logosnode_snapshot import _LOGOSNODE_STATS_STALE_AFTER_SECONDS
from logos.monitoring.cloud_health import CloudProviderHealth
from logos.routers import internal as internal_mod
from logos.routers import monitoring as monitoring_mod


class _FakeDBManager:
    deployments: ClassVar[list[dict]] = []
    providers: ClassVar[list[dict]] = []
    raise_on_enter: ClassVar[bool] = False

    def __enter__(self):
        if type(self).raise_on_enter:
            raise RuntimeError("db down")
        return self

    def __exit__(self, *args):
        return False

    def get_all_deployments(self):
        return list(type(self).deployments)

    def get_all_deployments_with_names(self):
        return list(type(self).deployments)

    def list_local_providers(self):
        return list(type(self).providers)


def _fresh_snapshot(capabilities: list[str], lanes: list[dict], node_health: dict | None = None) -> dict:
    runtime: dict = {"lanes": lanes}
    if node_health is not None:
        runtime["node_health"] = node_health
    return {
        "last_heartbeat": datetime.datetime.now(datetime.timezone.utc).isoformat(),
        "capabilities_models": capabilities,
        "runtime": runtime,
    }


class _FakeGateway:
    providers: ClassVar[list[CloudProviderHealth] | None] = []
    calls: ClassVar[int] = 0

    @classmethod
    async def fetch(cls):
        cls.calls += 1
        return None if cls.providers is None else list(cls.providers)


@pytest.fixture(autouse=True)
def clear_build_version(monkeypatch):
    monkeypatch.delenv("LOGOS_VERSION", raising=False)


@pytest.fixture(autouse=True)
def fake_gateway(monkeypatch):
    _FakeGateway.providers = []
    _FakeGateway.calls = 0
    monkeypatch.setattr(monitoring_mod, "fetch_cloud_provider_health", _FakeGateway.fetch)


@pytest.fixture(autouse=True)
def fake_db(monkeypatch):
    _FakeDBManager.deployments = []
    _FakeDBManager.providers = []
    _FakeDBManager.raise_on_enter = False
    monkeypatch.setattr(internal_mod, "DBManager", _FakeDBManager)
    monkeypatch.setattr(monitoring_mod, "DBManager", _FakeDBManager)
    monkeypatch.setattr(internal_mod, "_INTERNAL_SECRET", "test-secret")


def _patch_registry(monkeypatch, registry) -> None:
    # The /health and /internal/model_health handlers read the registry
    # through logos.main (the routers no longer keep their own binding), so
    # one patch covers both — and it is exactly the attribute
    # start_pipeline rebinds at startup, which router-local patches used to
    # hide.
    monkeypatch.setattr(main, "_logosnode_registry", registry)


def _body(response) -> dict:
    return json.loads(response.body)


def _internal_request(authorization: str = "Bearer test-secret") -> SimpleNamespace:
    return SimpleNamespace(headers={"authorization": authorization} if authorization else {})


def _health_request(client_ip: str = "203.0.113.1") -> SimpleNamespace:
    return SimpleNamespace(headers={}, client=SimpleNamespace(host=client_ip))


# ---------------------------------------------------------------------------
# /health — public liveness signal, no model catalogue
# ---------------------------------------------------------------------------


@pytest.mark.asyncio
async def test_local_up_returns_200_lean_payload(monkeypatch):
    monkeypatch.setenv("LOGOS_VERSION", "v1.2.3")
    _FakeDBManager.providers = [
        {"provider_id": 1, "name": "node-a", "provider_type": "logosnode"},
    ]
    _FakeDBManager.deployments = [
        {"model_id": 1, "model_name": "model-a", "provider_id": 1, "provider_name": "node-a", "type": "logosnode"},
    ]
    snapshots = {1: _fresh_snapshot(capabilities=["model-a"], lanes=[{"model": "model-a", "runtime_state": "loaded"}])}
    registry = MagicMock()
    registry.peek_runtime_snapshot = snapshots.get
    _patch_registry(monkeypatch, registry)

    response = await monitoring_mod.health(_health_request())

    assert response.status_code == 200
    body = _body(response)
    assert body["version"] == "v1.2.3"
    assert body["status"] == "UP"
    assert body["local_models"] == "UP"
    # /health stays a lean liveness signal — it is public, so the model
    # catalogue lives on /internal/model_health instead.
    assert "models" not in body


_LOCAL_NODE = {"provider_id": 1, "name": "node-a", "provider_type": "logosnode"}
_LOCAL_DEPLOYMENT = {
    "model_id": 1,
    "model_name": "model-a",
    "provider_id": 1,
    "provider_name": "node-a",
    "type": "logosnode",
}
_CLOUD_DEPLOYMENT = {
    "model_id": 2,
    "model_name": "model-d",
    "provider_id": 2,
    "provider_name": "openai",
    "type": "cloud",
}


def _serve(monkeypatch, *, local_up: bool, cloud_configured: bool) -> None:
    _FakeDBManager.providers = [_LOCAL_NODE]
    _FakeDBManager.deployments = [_LOCAL_DEPLOYMENT] + ([_CLOUD_DEPLOYMENT] if cloud_configured else [])
    snapshots = (
        {1: _fresh_snapshot(capabilities=["model-a"], lanes=[{"model": "model-a", "runtime_state": "loaded"}])}
        if local_up
        else {}
    )
    registry = MagicMock()
    registry.peek_runtime_snapshot = snapshots.get
    _patch_registry(monkeypatch, registry)


def _cloud(*states: str) -> list[CloudProviderHealth]:
    return [CloudProviderHealth(name=f"cloud-{i}", state=state) for i, state in enumerate(states)]


@pytest.mark.asyncio
async def test_local_down_returns_503_and_keeps_cloud_breakdown(monkeypatch):
    monkeypatch.setenv("LOGOS_VERSION", "v1.2.3")
    _serve(monkeypatch, local_up=False, cloud_configured=True)
    _FakeGateway.providers = _cloud("up")

    response = await monitoring_mod.health(_health_request())

    assert response.status_code == 503
    body = _body(response)
    assert body["version"] == "v1.2.3"
    # Cloud still serves, so the instance is degraded rather than down.
    assert body["status"] == "DEGRADED"
    assert body["local_models"] == "DOWN"
    assert body["cloud_models"] == "UP"
    assert "Cloud models may still be served" in body["detail"]
    assert "models" not in body


@pytest.mark.asyncio
async def test_all_cloud_providers_up_returns_200(monkeypatch):
    _serve(monkeypatch, local_up=True, cloud_configured=True)
    _FakeGateway.providers = _cloud("up", "up")

    response = await monitoring_mod.health(_health_request())

    assert response.status_code == 200
    assert _body(response) == {
        "status": "UP",
        "local_models": "UP",
        "cloud_models": "UP",
        "cloud_providers_total": 2,
        "cloud_providers_down": 0,
    }


@pytest.mark.asyncio
async def test_provider_without_evidence_counts_as_up(monkeypatch):
    _serve(monkeypatch, local_up=True, cloud_configured=True)
    _FakeGateway.providers = _cloud("up", "unknown")

    response = await monitoring_mod.health(_health_request())

    assert response.status_code == 200
    assert _body(response)["cloud_models"] == "UP"


@pytest.mark.asyncio
async def test_some_cloud_providers_down_returns_503_degraded(monkeypatch):
    _serve(monkeypatch, local_up=True, cloud_configured=True)
    _FakeGateway.providers = _cloud("up", "down", "up")

    response = await monitoring_mod.health(_health_request())

    assert response.status_code == 503
    body = _body(response)
    assert body["status"] == "DEGRADED"
    assert body["local_models"] == "UP"
    assert body["cloud_models"] == "DEGRADED"
    assert body["cloud_providers_total"] == 3
    assert body["cloud_providers_down"] == 1
    assert body["detail"] == "Some cloud providers are failing."


@pytest.mark.asyncio
async def test_all_cloud_providers_down_with_local_up_returns_503_degraded(monkeypatch):
    # A transport fault that fails every cloud request must surface even
    # while local workers keep the instance partly serving.
    _serve(monkeypatch, local_up=True, cloud_configured=True)
    _FakeGateway.providers = _cloud("down", "down")

    response = await monitoring_mod.health(_health_request())

    assert response.status_code == 503
    body = _body(response)
    assert body["status"] == "DEGRADED"
    assert body["cloud_models"] == "DOWN"
    assert body["cloud_providers_down"] == 2
    assert body["detail"] == "Every cloud provider is failing."


@pytest.mark.asyncio
async def test_all_cloud_providers_down_with_local_down_returns_503_down(monkeypatch):
    _serve(monkeypatch, local_up=False, cloud_configured=True)
    _FakeGateway.providers = _cloud("down")

    response = await monitoring_mod.health(_health_request())

    assert response.status_code == 503
    body = _body(response)
    assert body["status"] == "DOWN"
    assert body["local_models"] == "DOWN"
    assert body["cloud_models"] == "DOWN"
    assert "Every cloud provider is failing." in body["detail"]


@pytest.mark.asyncio
async def test_gateway_unreachable_reports_cloud_down(monkeypatch):
    _serve(monkeypatch, local_up=True, cloud_configured=True)
    _FakeGateway.providers = None

    response = await monitoring_mod.health(_health_request())

    assert response.status_code == 503
    body = _body(response)
    assert body["status"] == "DEGRADED"
    assert body["cloud_models"] == "DOWN"
    assert body["detail"] == "Cloud provider health is unavailable."
    assert "cloud_providers_total" not in body


@pytest.mark.asyncio
async def test_gateway_unreachable_with_local_down_reports_down(monkeypatch):
    _serve(monkeypatch, local_up=False, cloud_configured=True)
    _FakeGateway.providers = None

    response = await monitoring_mod.health(_health_request())

    assert response.status_code == 503
    assert _body(response)["status"] == "DOWN"


@pytest.mark.asyncio
async def test_no_cloud_configured_keeps_local_verdict_and_skips_gateway(monkeypatch):
    _serve(monkeypatch, local_up=True, cloud_configured=False)
    _FakeGateway.providers = None

    response = await monitoring_mod.health(_health_request())

    assert response.status_code == 200
    assert _body(response) == {"status": "UP", "local_models": "UP", "cloud_models": "DOWN"}
    assert _FakeGateway.calls == 0


@pytest.mark.asyncio
async def test_no_cloud_configured_and_local_down_returns_503_down(monkeypatch):
    _serve(monkeypatch, local_up=False, cloud_configured=False)

    response = await monitoring_mod.health(_health_request())

    assert response.status_code == 503
    body = _body(response)
    assert body["status"] == "DOWN"
    assert body["cloud_models"] == "DOWN"
    assert body["detail"] == "No local provider with a capable model is online. No cloud models are configured."


@pytest.mark.asyncio
async def test_health_body_carries_no_provider_names(monkeypatch):
    _serve(monkeypatch, local_up=True, cloud_configured=True)
    _FakeGateway.providers = [CloudProviderHealth(name="secret-provider-name", state="down")]

    response = await monitoring_mod.health(_health_request())

    assert "secret-provider-name" not in response.body.decode()


@pytest.mark.asyncio
async def test_legacy_local_provider_is_not_counted_as_cloud(monkeypatch):
    # "node" is a legacy local worker type: list_local_providers counts it
    # as local, so its deployment must not flip cloud_models to UP.
    _FakeDBManager.providers = [
        {"provider_id": 1, "name": "node-a", "provider_type": "logosnode"},
        {"provider_id": 2, "name": "legacy-node", "provider_type": "node"},
    ]
    _FakeDBManager.deployments = [
        {"model_id": 1, "model_name": "model-a", "provider_id": 1, "provider_name": "node-a", "type": "logosnode"},
        {"model_id": 2, "model_name": "model-b", "provider_id": 2, "provider_name": "legacy-node", "type": "node"},
    ]
    registry = MagicMock()
    registry.peek_runtime_snapshot = lambda pid: None
    _patch_registry(monkeypatch, registry)

    response = await monitoring_mod.health(_health_request())

    assert _body(response)["cloud_models"] == "DOWN"


@pytest.mark.asyncio
async def test_db_failure_reports_down(monkeypatch):
    _FakeDBManager.raise_on_enter = True
    registry = MagicMock()
    registry.peek_runtime_snapshot = lambda pid: None
    _patch_registry(monkeypatch, registry)

    response = await monitoring_mod.health(_health_request())

    assert response.status_code == 503
    body = _body(response)
    assert body["status"] == "DOWN"
    assert "models" not in body


@pytest.mark.asyncio
async def test_health_is_rate_limited_per_ip(monkeypatch):
    # /health runs a database query on every call and takes no credential, so
    # a caller cannot use it to generate unbounded load.
    from logos import rate_limiter as rate_limiter_mod

    monkeypatch.setattr(rate_limiter_mod, "PUBLIC_ENDPOINT_RPM", 2)
    monkeypatch.setattr(rate_limiter_mod, "_rate_limiter", rate_limiter_mod.InMemoryRateLimiter())
    registry = MagicMock()
    registry.peek_runtime_snapshot = lambda pid: None
    _patch_registry(monkeypatch, registry)

    request = _health_request("203.0.113.77")
    assert (await monitoring_mod.health(request)).status_code in (200, 503)
    assert (await monitoring_mod.health(request)).status_code in (200, 503)
    with pytest.raises(HTTPException) as exc:
        await monitoring_mod.health(request)
    assert exc.value.status_code == 429

    # A different source IP has its own, untouched budget.
    other = _health_request("203.0.113.78")
    assert (await monitoring_mod.health(other)).status_code in (200, 503)


# ---------------------------------------------------------------------------
# /internal/model_health — secret-gated per-model breakdown
# ---------------------------------------------------------------------------


@pytest.mark.asyncio
async def test_internal_model_health_requires_secret(monkeypatch):
    registry = MagicMock()
    registry.peek_runtime_snapshot = lambda pid: None
    _patch_registry(monkeypatch, registry)

    # No secret configured at all: the endpoint is disabled.
    monkeypatch.setattr(internal_mod, "_INTERNAL_SECRET", None)
    with pytest.raises(HTTPException) as exc:
        await internal_mod.internal_model_health(_internal_request("Bearer anything"))
    assert exc.value.status_code == 403

    monkeypatch.setattr(internal_mod, "_INTERNAL_SECRET", "test-secret")
    with pytest.raises(HTTPException) as exc:
        await internal_mod.internal_model_health(_internal_request("Bearer wrong"))
    assert exc.value.status_code == 401
    with pytest.raises(HTTPException) as exc:
        await internal_mod.internal_model_health(_internal_request(""))
    assert exc.value.status_code == 401


@pytest.mark.asyncio
async def test_internal_model_health_reports_200_with_model_breakdown(monkeypatch):
    _FakeDBManager.providers = [
        {"provider_id": 1, "name": "node-a", "provider_type": "logosnode"},
    ]
    _FakeDBManager.deployments = [
        {"model_id": 1, "model_name": "model-a", "provider_id": 1, "provider_name": "node-a", "type": "logosnode"},
    ]
    snapshots = {1: _fresh_snapshot(capabilities=["model-a"], lanes=[{"model": "model-a", "runtime_state": "loaded"}])}
    registry = MagicMock()
    registry.peek_runtime_snapshot = snapshots.get
    _patch_registry(monkeypatch, registry)

    response = await internal_mod.internal_model_health(_internal_request())

    assert response.status_code == 200
    assert _body(response)["models"] == [{"name": "model-a", "status": "UP"}]


@pytest.mark.asyncio
async def test_internal_model_health_returns_503_when_local_down(monkeypatch):
    # 503 mirrors /health; the body still carries the breakdown, so cloud
    # models that are still serveable stay visible to the webservice client.
    _FakeDBManager.providers = [
        {"provider_id": 1, "name": "node-a", "provider_type": "logosnode"},
    ]
    _FakeDBManager.deployments = [
        {"model_id": 1, "model_name": "model-a", "provider_id": 1, "provider_name": "node-a", "type": "logosnode"},
        {"model_id": 2, "model_name": "model-d", "provider_id": 2, "provider_name": "openai", "type": "cloud"},
    ]
    registry = MagicMock()
    registry.peek_runtime_snapshot = lambda pid: None
    _patch_registry(monkeypatch, registry)

    response = await internal_mod.internal_model_health(_internal_request())

    assert response.status_code == 503
    assert _body(response)["models"] == [
        {"name": "model-a", "status": "DOWN"},
        {"name": "model-d", "status": "UP"},
    ]


@pytest.mark.asyncio
async def test_models_report_overall_status_per_model(monkeypatch):
    _FakeDBManager.providers = [
        {"provider_id": 1, "name": "node-a", "provider_type": "logosnode"},
        {"provider_id": 2, "name": "node-b", "provider_type": "logosnode"},
        {"provider_id": 3, "name": "node-c", "provider_type": "logosnode"},
    ]
    _FakeDBManager.deployments = [
        {"model_id": 1, "model_name": "model-a", "provider_id": 1, "provider_name": "node-a", "type": "logosnode"},
        {"model_id": 1, "model_name": "model-a", "provider_id": 2, "provider_name": "node-b", "type": "logosnode"},
        {"model_id": 1, "model_name": "model-a", "provider_id": 4, "provider_name": "openai", "type": "cloud"},
        {"model_id": 2, "model_name": "model-b", "provider_id": 1, "provider_name": "node-a", "type": "logosnode"},
        {"model_id": 3, "model_name": "model-c", "provider_id": 1, "provider_name": "node-a", "type": "logosnode"},
        {"model_id": 4, "model_name": "model-d", "provider_id": 4, "provider_name": "openai", "type": "cloud"},
        {"model_id": 5, "model_name": "model-e", "provider_id": 3, "provider_name": "node-c", "type": "logosnode"},
        {"model_id": 6, "model_name": "model-f", "provider_id": 1, "provider_name": "node-a", "type": "logosnode"},
    ]

    node_a = _fresh_snapshot(
        capabilities=["model-a", "model-b", "model-c"],
        lanes=[
            {"model": "model-a", "runtime_state": "loaded"},
            {"model": "model-b", "runtime_state": "sleeping"},
        ],
    )
    stale = (
        datetime.datetime.now(datetime.timezone.utc)
        - datetime.timedelta(seconds=_LOGOSNODE_STATS_STALE_AFTER_SECONDS + 60)
    ).isoformat()
    node_b = _fresh_snapshot(capabilities=["model-a"], lanes=[{"model": "model-a", "runtime_state": "running"}])
    node_b["last_heartbeat"] = stale
    node_c = _fresh_snapshot(
        capabilities=["model-e"],
        lanes=[{"model": "model-e", "runtime_state": "loaded"}],
        node_health={"healthy": False, "reason_code": "gpu-error"},
    )
    snapshots = {1: node_a, 2: node_b, 3: node_c}
    registry = MagicMock()
    registry.peek_runtime_snapshot = snapshots.get
    _patch_registry(monkeypatch, registry)

    response = await internal_mod.internal_model_health(_internal_request())

    body = _body(response)
    by_name = {model["name"]: model["status"] for model in body["models"]}
    # Warm lane on node-a wins over the offline node-b and the cloud deployment.
    assert by_name["model-a"] == "UP"
    # Sleeping lane: still serveable (a wake is fast).
    assert by_name["model-b"] == "UP"
    # Calibrated but no lane loaded: a cold load is needed -> DEGRADED.
    assert by_name["model-c"] == "DEGRADED"
    # Cloud deployment: UP whenever configured.
    assert by_name["model-d"] == "UP"
    # Warm lane on a node reporting unhealthy hardware -> DEGRADED.
    assert by_name["model-e"] == "DEGRADED"
    # Online worker without the model calibrated -> DOWN.
    assert by_name["model-f"] == "DOWN"


@pytest.mark.asyncio
async def test_model_entries_expose_only_name_and_status(monkeypatch):
    _FakeDBManager.providers = [
        {"provider_id": 1, "name": "node-a", "provider_type": "logosnode"},
    ]
    _FakeDBManager.deployments = [
        {"model_id": 1, "model_name": "model-a", "provider_id": 1, "provider_name": "node-a", "type": "logosnode"},
    ]
    snapshots = {1: _fresh_snapshot(capabilities=["model-a"], lanes=[{"model": "model-a", "runtime_state": "loaded"}])}
    registry = MagicMock()
    registry.peek_runtime_snapshot = snapshots.get
    _patch_registry(monkeypatch, registry)

    response = await internal_mod.internal_model_health(_internal_request())

    for model in _body(response)["models"]:
        assert set(model) == {"name", "status"}


@pytest.mark.asyncio
async def test_models_sorted_by_name(monkeypatch):
    _FakeDBManager.providers = []
    _FakeDBManager.deployments = [
        {"model_id": 2, "model_name": "zeta", "provider_id": 3, "provider_name": "openai", "type": "cloud"},
        {"model_id": 1, "model_name": "alpha", "provider_id": 3, "provider_name": "openai", "type": "cloud"},
    ]
    registry = MagicMock()
    registry.peek_runtime_snapshot = lambda pid: None
    _patch_registry(monkeypatch, registry)

    response = await internal_mod.internal_model_health(_internal_request())

    assert [model["name"] for model in _body(response)["models"]] == ["alpha", "zeta"]


@pytest.mark.asyncio
async def test_db_failure_reports_503_with_empty_models(monkeypatch):
    _FakeDBManager.raise_on_enter = True
    registry = MagicMock()
    registry.peek_runtime_snapshot = lambda pid: None
    _patch_registry(monkeypatch, registry)

    response = await internal_mod.internal_model_health(_internal_request())

    assert response.status_code == 503
    assert _body(response)["models"] == []


# ---------------------------------------------------------------------------
# /metrics — cloud provider gauge from the inference gateway
# ---------------------------------------------------------------------------


@pytest.mark.asyncio
async def test_metrics_scrape_refreshes_cloud_provider_gauge(monkeypatch):
    monkeypatch.setattr(monitoring_mod, "_PROMETHEUS_API_KEY", "metrics-key")
    _FakeGateway.providers = [CloudProviderHealth(name="cloud-a", state="down")]

    response = await monitoring_mod.prometheus_metrics(SimpleNamespace(headers={"authorization": "Bearer metrics-key"}))

    assert 'logos_cloud_provider_up{provider="cloud-a"} 0.0' in response.body.decode()
    assert _FakeGateway.calls == 1


@pytest.mark.asyncio
async def test_metrics_rejects_wrong_key_before_calling_gateway(monkeypatch):
    monkeypatch.setattr(monitoring_mod, "_PROMETHEUS_API_KEY", "metrics-key")

    with pytest.raises(HTTPException) as exc:
        await monitoring_mod.prometheus_metrics(SimpleNamespace(headers={"authorization": "Bearer wrong"}))

    assert exc.value.status_code == 401
    assert _FakeGateway.calls == 0
