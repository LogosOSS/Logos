"""Reading cloud provider health from the inference gateway, and its Prometheus gauge."""

import httpx
import pytest
from prometheus_client import generate_latest

from logos.monitoring import cloud_health
from logos.monitoring import prometheus_metrics as prom
from logos.monitoring.cloud_health import CloudProviderHealth, fetch_cloud_provider_health


@pytest.fixture
def gateway(monkeypatch):
    """Route the module's httpx client to a handler the test sets."""
    monkeypatch.setenv("LOGOS_INFERENCE_GATEWAY_URL", "http://gateway.test:8081/")
    monkeypatch.setenv("LOGOS_INTERNAL_SECRET", "internal-secret")
    seen: list[httpx.Request] = []
    state = {"handler": lambda request: httpx.Response(200, json={"providers": []})}

    def handle(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return state["handler"](request)

    real_client = httpx.AsyncClient

    def client(**kwargs):
        return real_client(transport=httpx.MockTransport(handle), **kwargs)

    monkeypatch.setattr(cloud_health.httpx, "AsyncClient", client)
    return state, seen


async def test_reads_provider_states_with_the_internal_secret(gateway):
    state, seen = gateway
    state["handler"] = lambda request: httpx.Response(
        200,
        json={
            "providers": [
                {"id": 1, "name": "cloud-a", "state": "up", "consecutive_failures": 0},
                {"id": 2, "name": "cloud-b", "state": "down", "consecutive_failures": 3},
            ],
            "providers_total": 2,
            "providers_down": 1,
        },
    )

    providers = await fetch_cloud_provider_health()

    assert providers == [CloudProviderHealth("cloud-a", "up"), CloudProviderHealth("cloud-b", "down")]
    assert [p.down for p in providers] == [False, True]
    assert str(seen[0].url) == "http://gateway.test:8081/internal/cloud_health"
    assert seen[0].headers["authorization"] == "Bearer internal-secret"


@pytest.mark.parametrize(
    "response",
    [
        httpx.Response(503, json={"detail": "Cloud provider health is not loaded yet"}),
        httpx.Response(401, json={"detail": "Invalid internal authorization"}),
        httpx.Response(200, text="not json"),
        httpx.Response(200, json={"unexpected": True}),
        httpx.Response(200, json={"providers": [{"name": "cloud-a"}]}),
    ],
)
async def test_unusable_answers_are_unavailable(gateway, response):
    state, _ = gateway
    state["handler"] = lambda request: response

    assert await fetch_cloud_provider_health() is None


async def test_unreachable_gateway_is_unavailable(gateway):
    state, _ = gateway

    def refuse(request):
        raise httpx.ConnectError("connection refused", request=request)

    state["handler"] = refuse

    assert await fetch_cloud_provider_health() is None


async def test_timeout_is_unavailable(gateway):
    state, _ = gateway

    def slow(request):
        raise httpx.ReadTimeout("timed out", request=request)

    state["handler"] = slow

    assert await fetch_cloud_provider_health() is None


@pytest.mark.parametrize(
    ("url", "secret"),
    [("", "internal-secret"), ("ftp://gateway.test", "internal-secret"), ("http://gateway.test:8081", "")],
)
async def test_missing_configuration_skips_the_call(gateway, monkeypatch, url, secret):
    _, seen = gateway
    monkeypatch.setenv("LOGOS_INFERENCE_GATEWAY_URL", url)
    monkeypatch.setenv("LOGOS_INTERNAL_SECRET", secret)

    assert await fetch_cloud_provider_health() is None
    assert seen == []


def _gauge_lines() -> list[str]:
    text = generate_latest(prom.registry).decode()
    return [line for line in text.splitlines() if line.startswith("logos_cloud_provider_up{")]


def test_gauge_publishes_one_series_per_provider_and_clears_on_unavailable():
    prom.update_cloud_provider_metrics(
        [
            CloudProviderHealth("cloud-a", "up"),
            CloudProviderHealth("cloud-b", "down"),
            CloudProviderHealth("cloud-c", "unknown"),
            CloudProviderHealth("cloud-a", "down"),
        ]
    )
    assert sorted(_gauge_lines()) == [
        'logos_cloud_provider_up{provider="cloud-a"} 0.0',
        'logos_cloud_provider_up{provider="cloud-b"} 0.0',
        'logos_cloud_provider_up{provider="cloud-c"} 1.0',
    ]

    prom.update_cloud_provider_metrics([CloudProviderHealth("cloud-c", "up")])
    assert _gauge_lines() == ['logos_cloud_provider_up{provider="cloud-c"} 1.0']

    prom.update_cloud_provider_metrics(None)
    assert _gauge_lines() == []
