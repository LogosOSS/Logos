import httpx
import pytest
from fastapi import HTTPException

from logos.billing import provider_spend


@pytest.mark.parametrize("status,expected", [(204, None), (402, 402), (200, 503), (401, 503), (503, 503), (302, 503)])
async def test_checks_only_the_selected_provider(monkeypatch, status, expected):
    monkeypatch.setenv("LOGOS_INFERENCE_GATEWAY_URL", "http://gateway.test")
    monkeypatch.setenv("LOGOS_INTERNAL_SECRET", "local-test-secret")
    seen = []

    def handler(request):
        seen.append(request)
        return httpx.Response(status)

    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as client:
        monkeypatch.setattr(provider_spend, "_client", client)
        if expected:
            with pytest.raises(HTTPException) as error:
                await provider_spend.check(42)
            assert error.value.status_code == expected
        else:
            await provider_spend.check(42)
    assert len(seen) == 1
    assert seen[0].url.path == "/internal/provider-spend/status"
    assert seen[0].url.query == b"provider_id=42"
    assert seen[0].headers["Authorization"] == "Bearer local-test-secret"


@pytest.mark.parametrize("provider_id", [None, -1, 0, 2**31, True, "22"])
async def test_invalid_provider_fails_closed(provider_id):
    with pytest.raises(HTTPException) as error:
        await provider_spend.check(provider_id)
    assert error.value.status_code == 503


async def test_startup_and_local_traffic_do_not_fetch_admission(monkeypatch):
    calls = []
    transport = httpx.MockTransport(lambda request: calls.append(request))
    real_client = httpx.AsyncClient
    monkeypatch.setattr(httpx, "AsyncClient", lambda **options: real_client(transport=transport, **options))
    async with provider_spend.admission_client():
        from types import SimpleNamespace

        from logos.main import _check_cloud_spend

        await _check_cloud_spend(SimpleNamespace(provider_type="logosnode"), 42)
    assert calls == []
    assert provider_spend._client is None
