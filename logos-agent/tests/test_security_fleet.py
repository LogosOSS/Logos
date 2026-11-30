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


async def test_limit_body_rejects_oversized_or_undeclared_posts():
    from fastapi import HTTPException
    from starlette.requests import Request

    from app.security_fleet import limit_body

    def request(method, headers):
        return Request({"type": "http", "method": method, "headers": headers})

    await limit_body(request("POST", [(b"content-length", b"10")]), 100)
    for headers in ([(b"content-length", b"101")], []):
        with pytest.raises(HTTPException) as caught:
            await limit_body(request("POST", headers), 100)
        assert caught.value.status_code == 413
