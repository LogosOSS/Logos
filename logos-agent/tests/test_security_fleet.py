from datetime import datetime, timedelta, timezone

import pytest
from pydantic import ValidationError

from app.security_fleet_models import InventoryInput

IMAGE = "sha256:" + "a" * 64


def host(key="app01.example.org", **extra):
    return {"key": key, "kind": "vm", "display_name": key.split(".")[0], **extra}


def inventory(hosts=None, observed_at="2026-11-30T10:00:00Z", **extra):
    return {
        "source": "fleet-orchestrator",
        "observed_at": observed_at,
        "complete": True,
        "hosts": [host()] if hosts is None else hosts,
        **extra,
    }


def test_inventory_rejects_duplicate_host_keys():
    with pytest.raises(ValidationError, match="unique"):
        InventoryInput(**inventory([host("a.example.org"), host("A.example.org")]))


def test_inventory_lowercases_host_keys():
    body = InventoryInput(**inventory([host("App01.Example.ORG")]))
    assert body.hosts[0].key == "app01.example.org"
    with pytest.raises(ValidationError):
        InventoryInput(**inventory([host("not a host")]))


def test_inventory_requires_timezone_and_no_future():
    with pytest.raises(ValidationError, match="timezone"):
        InventoryInput(**inventory(observed_at="2026-11-30T10:00:00"))
    future = (datetime.now(timezone.utc) + timedelta(minutes=10)).isoformat()
    with pytest.raises(ValidationError, match="future"):
        InventoryInput(**inventory(observed_at=future))
    soon = (datetime.now(timezone.utc) + timedelta(minutes=2)).isoformat()
    InventoryInput(**inventory(observed_at=soon))


def test_inventory_limits():
    hosts = [host(f"h{i}.example.org") for i in range(2001)]
    with pytest.raises(ValidationError):
        InventoryInput(**inventory(hosts))
    with pytest.raises(ValidationError):
        InventoryInput(**inventory([host(groups={f"g{i}": "x" for i in range(9)})]))
    with pytest.raises(ValidationError):
        InventoryInput(**inventory([host(packages={f"p{i}": "1" for i in range(301)})]))
    containers = [{"name": f"c{i}", "image_id": IMAGE} for i in range(301)]
    with pytest.raises(ValidationError):
        InventoryInput(**inventory([host(containers=containers)]))
    with pytest.raises(ValidationError):
        InventoryInput(**inventory([host(containers=[{"name": "c", "image_id": "sha256:short"}])]))
    with pytest.raises(ValidationError):
        InventoryInput(**inventory(extra_field=1))


async def post(path, headers=None, content=b"{}"):
    import httpx

    from app import main

    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=main.app), base_url="http://test") as client:
        return await client.post(path, headers=headers or {}, content=content)


async def test_oversized_inventory_is_rejected_before_auth():
    response = await post("/security/inventory", {"content-length": str(8 * 1024 * 1024 + 1)})
    assert response.status_code == 413
    response = await post("/security/scans/trivy", {"content-length": str(16 * 1024 * 1024 + 1)})
    assert response.status_code == 413


async def test_inventory_without_content_length_is_411():
    async def chunks():
        yield b"{}"

    assert (await post("/security/inventory", content=chunks())).status_code == 411
    assert (await post("/security/inventory", {"content-length": "1e3"})).status_code == 411


async def test_other_routes_are_not_limited():
    big = {"content-length": str(64 * 1024 * 1024)}
    assert (await post("/security/inventory/other", big)).status_code != 413
    assert (await post("/security/incidents", {"content-length": "2"})).status_code in {401, 403, 422}
