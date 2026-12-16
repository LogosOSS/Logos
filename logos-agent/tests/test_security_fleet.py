from datetime import datetime, timedelta, timezone

import pytest
from app.security_fleet_models import InventoryInput
from pydantic import ValidationError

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


def container(**extra):
    return {"name": "db", "image_id": IMAGE, **extra}


def port(host_port=5432, **extra):
    return {"container_port": 5432, "host_port": host_port, **extra}


def test_exposure_is_optional_and_unreported_differs_from_none():
    plain = InventoryInput(**inventory([host(containers=[container()])])).hosts[0]
    assert plain.firewall is None
    assert (plain.containers[0].published_ports, plain.containers[0].networks) == (None, None)
    reported = InventoryInput(**inventory([host(containers=[container(published_ports=[], networks=[])])]))
    assert (reported.hosts[0].containers[0].published_ports, reported.hosts[0].containers[0].networks) == ([], [])


def test_omitted_firewall_rules_are_unknown_and_differ_from_none():
    unknown = InventoryInput(**inventory([host(firewall={"active": True, "default_incoming": "deny"})]))
    assert unknown.hosts[0].firewall.rules is None
    assert unknown.hosts[0].firewall.model_dump()["rules"] is None
    empty = InventoryInput(**inventory([host(firewall={"active": True, "default_incoming": "deny", "rules": []})]))
    assert empty.hosts[0].firewall.rules == []


def test_published_ports_and_networks_are_normalised():
    ports = [
        port(8443, host_ip="0:0::0", protocol="udp"),
        port(80, host_ip=""),
        port(80, host_ip=""),
        port(8443, host_ip="::"),
    ]
    parsed = (
        InventoryInput(
            **inventory([host(containers=[container(published_ports=ports, networks=["web", "app_default", "web"])])])
        )
        .hosts[0]
        .containers[0]
    )
    assert [(p.host_port, p.protocol, p.host_ip) for p in parsed.published_ports] == [
        (80, "tcp", None),
        (8443, "tcp", "::"),
        (8443, "udp", "::"),
    ]
    assert parsed.networks == ["app_default", "web"]


@pytest.mark.parametrize(
    "extra",
    [
        {"published_ports": [port(0)]},
        {"published_ports": [port(host_ip="localhost")]},
        {"published_ports": [port(protocol="icmp")]},
        {"published_ports": [port(i) for i in range(1, 102)]},
        {"networks": [""]},
        {"networks": [f"n{i}" for i in range(21)]},
    ],
)
def test_invalid_container_exposure_is_rejected(extra):
    with pytest.raises(ValidationError):
        InventoryInput(**inventory([host(containers=[container(**extra)])]))


def test_firewall_rules_are_validated_and_sources_normalised():
    rules = [
        {"action": "allow", "protocol": "tcp", "port": "443"},
        {"action": "allow", "port": "8000:8010", "source": "192.0.2.7/24"},
        {"action": "deny", "source": "2001:db8::1/32"},
    ]
    firewall = (
        InventoryInput(**inventory([host(firewall={"active": True, "default_incoming": "deny", "rules": rules})]))
        .hosts[0]
        .firewall
    )
    assert [(r.action, r.protocol, r.port, r.source) for r in firewall.rules] == [
        ("allow", "tcp", "443", "any"),
        ("allow", "any", "8000:8010", "192.0.2.0/24"),
        ("deny", "any", None, "2001:db8::/32"),
    ]
    assert firewall.filters_published_ports is None
    for rule in (
        {"action": "allow", "port": "443:80"},
        {"action": "allow", "port": "70000"},
        {"action": "allow", "port": "http"},
        {"action": "allow", "source": "everywhere"},
        {"action": "accept"},
    ):
        with pytest.raises(ValidationError):
            InventoryInput(**inventory([host(firewall={"active": True, "rules": [rule]})]))


def test_route_rules_and_the_routed_default_are_validated():
    rules = [
        {"action": "allow", "protocol": "tcp", "port": "22"},
        {"direction": "route", "action": "allow", "protocol": "tcp", "port": "443"},
        {"direction": "route", "action": "allow", "source": "10.0.0.0/8"},
    ]
    firewall = (
        InventoryInput(
            **inventory(
                [
                    host(
                        firewall={
                            "active": True,
                            "filters_published_ports": True,
                            "default_routed": "deny",
                            "rules": rules,
                        }
                    )
                ]
            )
        )
        .hosts[0]
        .firewall
    )
    assert [(r.direction, r.port, r.source) for r in firewall.rules] == [
        ("in", "22", "any"),
        ("route", "443", "any"),
        ("route", None, "10.0.0.0/8"),
    ]
    assert firewall.default_routed == "deny"
    assert InventoryInput(**inventory([host(firewall={"active": True})])).hosts[0].firewall.default_routed is None
    for bad in ({"rules": [{"direction": "out", "action": "allow"}]}, {"default_routed": "limit"}):
        with pytest.raises(ValidationError):
            InventoryInput(**inventory([host(firewall={"active": True, **bad})]))


def test_route_rule_destinations_are_validated_and_normalised():
    rules = [
        {"direction": "route", "action": "allow", "port": "80", "destination": "172.18.0.5"},
        {"direction": "route", "action": "allow", "port": "80"},
    ]
    firewall = InventoryInput(**inventory([host(firewall={"active": True, "rules": rules})])).hosts[0].firewall
    assert [r.destination for r in firewall.rules] == ["172.18.0.5/32", "any"]
    with pytest.raises(ValidationError):
        InventoryInput(
            **inventory([host(firewall={"active": True, "rules": [{"action": "allow", "destination": "web"}]})])
        )


def test_the_rule_limit_covers_both_directions():
    from app.security_fleet_models import MAX_FIREWALL_RULES

    half = MAX_FIREWALL_RULES // 2
    rules = [{"action": "allow", "port": "22"}] * half + [{"direction": "route", "action": "allow"}] * half
    InventoryInput(**inventory([host(firewall={"active": True, "rules": rules})]))
    with pytest.raises(ValidationError):
        InventoryInput(**inventory([host(firewall={"active": True, "rules": rules + [rules[-1]]})]))


def test_host_facts_keep_route_rules_in_order_with_their_direction():
    from app.security_fleet import _facts

    rules = [{"direction": "route", "action": "allow", "port": "443"}, {"action": "allow", "port": "22"}]
    reported = InventoryInput(
        **inventory([host(firewall={"active": True, "default_routed": "deny", "rules": rules})])
    ).hosts[0]
    firewall = _facts(reported)["firewall"]
    assert firewall["default_routed"] == "deny"
    assert [(r["direction"], r["port"]) for r in firewall["rules"]] == [("route", "443"), ("in", "22")]


def test_network_evidence_lists_other_peers_and_caps_them():
    from app.security_fleet import MAX_PEERS, _network_evidence

    members = {("h", "app"): ["db", "web"], ("h", "big"): [f"c{i:02}" for i in range(MAX_PEERS + 3)]}
    assert _network_evidence("h", "db", "app", members, {}) == {"name": "app", "peers": ["web"]}
    assert _network_evidence("h", "db", "other", members, {}) == {"name": "other", "peers": []}
    assert _network_evidence("h", "db", "host", members, {}) == {"name": "host"}
    big = _network_evidence("h", "c00", "big", members, {})
    assert len(big["peers"]) == MAX_PEERS and big["more_peers"] == 2 and "c00" not in big["peers"]


def test_network_evidence_counts_containers_with_unknown_networks():
    from app.security_fleet import _network_evidence

    members = {("h", "app"): ["db"]}
    unknown = {"h": 2, "other": 5}
    assert _network_evidence("h", "db", "app", members, unknown) == {"name": "app", "peers": [], "unknown_peers": 2}
    assert _network_evidence("h", "db", "host", members, unknown) == {"name": "host"}
    assert _network_evidence("h", "db", "app", members, {"h": 0}) == {"name": "app", "peers": []}


async def post(path, headers=None, content=b"{}"):
    import httpx
    from app import main

    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=main.app), base_url="http://test") as client:
        return await client.post(path, headers=headers or {}, content=content)


async def test_oversized_inventory_is_rejected_before_auth():
    response = await post("/security/inventory", {"content-length": str(8 * 1024 * 1024 + 1)})
    assert response.status_code == 413
    response = await post("/security/scans/trivy", {"content-length": str(64 * 1024 * 1024 + 1)})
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


# --- rating, classification and fingerprint ---

from app.security_fleet import classify_host, effective_rating, evidence_fingerprint  # noqa: E402

OVERRIDE = {"rating": "low", "reason": "Mitigated by the edge proxy configuration."}


def test_effective_rating_precedence():
    assert effective_rating("urgent", OVERRIDE, "CRITICAL", True) == "low"
    assert effective_rating("not_relevant", None, "CRITICAL", True) == "not_relevant"
    assert effective_rating("relevant", None, "HIGH", False) == "relevant"
    assert effective_rating(None, OVERRIDE, "HIGH", False) == "low"


def test_unrated_critical_or_kev_is_armed_high_is_pending():
    assert effective_rating(None, None, "CRITICAL", False) == "unconfirmed"
    assert effective_rating(None, None, "HIGH", True) == "unconfirmed"
    assert effective_rating(None, None, "MEDIUM", True) == "unconfirmed"
    assert effective_rating(None, None, "HIGH", False) is None
    assert effective_rating(None, None, "MEDIUM", False) is None


@pytest.mark.parametrize(
    "coverage, fully_scanned, ratings, expected",
    [
        ("ok", True, ["urgent"], "critical"),
        ("ok", True, [None, "unconfirmed", "low"], "critical"),
        ("stale", False, ["unconfirmed"], "critical"),
        ("failed", True, ["urgent"], "critical"),
        ("not_covered", False, ["relevant"], "unknown"),
        ("stale", True, [], "unknown"),
        ("ok", False, [], "unknown"),
        ("ok", False, ["relevant"], "unknown"),
        ("ok", True, ["relevant", "low", None], "relevant"),
        ("ok", True, ["low", "not_relevant", None], "clean"),
        ("ok", True, [], "clean"),
    ],
)
def test_classify_host_table(coverage, fully_scanned, ratings, expected):
    assert classify_host(coverage, fully_scanned, ratings) == expected


def test_fingerprint_is_order_independent():
    first = {
        "advisory_id": "CVE-2026-1234",
        "subjects": [
            {"kind": "image", "key": "sha256:1", "hosts": [{"key": "a.example.org"}, {"key": "b.example.org"}]},
            {"kind": "host", "key": "c.example.org", "hosts": []},
        ],
        "answers": [{"question": "q1", "answer": "a1"}, {"question": "q2", "answer": "a2"}],
    }
    second = {
        "answers": [{"answer": "a2", "question": "q2"}, {"answer": "a1", "question": "q1"}],
        "subjects": [
            {"hosts": [], "key": "c.example.org", "kind": "host"},
            {"hosts": [{"key": "b.example.org"}, {"key": "a.example.org"}], "key": "sha256:1", "kind": "image"},
        ],
        "advisory_id": "CVE-2026-1234",
    }
    fingerprint = evidence_fingerprint(first)
    assert len(fingerprint) == 64 and int(fingerprint, 16) >= 0
    assert evidence_fingerprint(second) == fingerprint
    assert evidence_fingerprint({**first, "answers": []}) != fingerprint


def test_image_scan_labels_keep_os_image_and_package_locations_distinct():
    def fingerprint(target, kind="image", key=IMAGE):
        subject = {"kind": kind, "key": key, "findings": [{"target": target}]}
        return evidence_fingerprint({"subjects": [subject]})

    other = "sha256:" + "b" * 64
    direct = f"registry.example.org/app@{other} (debian 12)"
    sbom = f"/scans/{IMAGE}.cdx.json (debian 12)"
    assert fingerprint(direct) == fingerprint(sbom)
    assert fingerprint(direct) != fingerprint(direct, key=other)
    assert fingerprint(direct) != fingerprint(sbom.replace(IMAGE, other))
    assert fingerprint(direct) != fingerprint(sbom.replace("12", "13"))
    assert fingerprint("app/requirements.txt") != fingerprint("test/requirements.txt")
    assert fingerprint(direct, "host") != fingerprint(sbom, "host")


def test_fingerprint_changes_with_a_rule_direction_or_the_routed_default():
    def evidence(rule_direction="in", default_routed=None):
        firewall = {
            "active": True,
            "default_routed": default_routed,
            "rules": [{"direction": rule_direction, "action": "allow", "port": "443"}],
        }
        return {"subjects": [{"hosts": [{"key": "a.example.org", "firewall": firewall}]}]}

    base = evidence_fingerprint(evidence())
    assert evidence_fingerprint(evidence(rule_direction="route")) != base
    assert evidence_fingerprint(evidence(default_routed="deny")) != base


def test_fingerprint_keeps_firewall_rule_order_only():
    deny = {"action": "deny", "protocol": "tcp", "port": "5432", "source": "any"}
    allow = {"action": "allow", "protocol": "any", "port": None, "source": "any"}
    containers = [{"name": "app-db-1"}, {"name": "app-web-1"}]

    def evidence(rules, items):
        firewall = {"active": True, "default_incoming": "deny", "rules": rules}
        return {"subjects": [{"hosts": [{"key": "a.example.org", "firewall": firewall, "containers": items}]}]}

    fingerprint = evidence_fingerprint(evidence([deny, allow], containers))
    assert evidence_fingerprint(evidence([deny, allow], containers[::-1])) == fingerprint
    assert evidence_fingerprint(evidence([allow, deny], containers)) != fingerprint
    assert evidence_fingerprint(evidence(None, containers)) != evidence_fingerprint(evidence([], containers))


def test_fingerprint_ignores_the_advisory_description_but_not_the_title():
    evidence = {"advisory_id": "CVE-2026-1234", "advisory": {"title": "Overflow", "description": "Old text."}}
    fingerprint = evidence_fingerprint(evidence)
    assert evidence_fingerprint({**evidence, "advisory": {"title": "Overflow", "description": "New text."}}) == (
        fingerprint
    )
    assert evidence_fingerprint({**evidence, "advisory": {"title": "Heap overflow", "description": "Old text."}}) != (
        fingerprint
    )


def test_critical_is_always_assessed(monkeypatch):
    from dataclasses import replace

    from app import security_fleet

    for configured, ranks in ((("HIGH",), [4, 5]), ((), [5]), (("LOW", "CRITICAL"), [2, 5])):
        monkeypatch.setattr(
            security_fleet, "settings", replace(security_fleet.settings, fleet_assess_severities=configured)
        )
        assert security_fleet.assess_ranks() == ranks


def test_unknown_assess_severities_are_logged_and_dropped(monkeypatch, caplog):
    from app import config

    monkeypatch.setenv("LOGOS_AGENT_FLEET_ASSESS_SEVERITIES", "high, Severe,medium")
    with caplog.at_level("WARNING", logger="app.config"):
        values = config._severities("LOGOS_AGENT_FLEET_ASSESS_SEVERITIES", ("CRITICAL",))
    assert values == ("HIGH", "MEDIUM")
    assert "SEVERE" in caplog.text


async def test_a_large_host_detail_is_compressed(monkeypatch):
    import gzip
    import json

    import httpx
    from app import auth, main, security_fleet_views

    findings = [
        {"advisory_id": f"CVE-2099-{i}", "scanned_at": datetime(2026, 12, 1, tzinfo=timezone.utc)} for i in range(5000)
    ]

    async def detail(key):
        return {"host": {"key": key}, "containers": [], "findings": findings if key == "big.example.org" else []}

    monkeypatch.setattr(security_fleet_views, "host_detail", detail)
    main.app.dependency_overrides[main.require_agent_operator] = lambda: auth.Principal(
        "u", "u", frozenset({"logos_admin"})
    )
    try:
        async with httpx.AsyncClient(transport=httpx.ASGITransport(app=main.app), base_url="http://test") as client:
            small = await client.get("/security/fleet/hosts/small.example.org")
            plain = await client.get("/security/fleet/hosts/big.example.org", headers={"accept-encoding": "identity"})
            refused = await client.get(
                "/security/fleet/hosts/big.example.org", headers={"accept-encoding": "br, gzip;q=0"}
            )
            async with client.stream(
                "GET", "/security/fleet/hosts/BIG.example.org", headers={"accept-encoding": "GZip; q=0.5"}
            ) as packed:
                raw = b"".join([chunk async for chunk in packed.aiter_raw()])
    finally:
        main.app.dependency_overrides.clear()
    assert "content-encoding" not in small.headers and small.json()["findings"] == []
    assert "content-encoding" not in plain.headers and len(plain.json()["findings"]) == 5000
    assert "content-encoding" not in refused.headers and refused.content == plain.content
    assert plain.headers["vary"] == packed.headers["vary"] == "Accept-Encoding"
    assert packed.headers["content-encoding"] == "gzip" and len(raw) < len(plain.content) / 5
    assert json.loads(gzip.decompress(raw)) == plain.json()


@pytest.mark.parametrize("role", ["app_admin", "app_developer"])
async def test_fleet_views_reject_non_logos_admins(role, monkeypatch):
    import httpx
    from app import auth, main

    principal = auth.Principal("u", "u", frozenset({role}))

    async def non_admin(request):
        return principal

    main.app.dependency_overrides[auth.current_principal] = lambda: principal
    monkeypatch.setattr(auth, "current_principal", non_admin)
    try:
        async with httpx.AsyncClient(transport=httpx.ASGITransport(app=main.app), base_url="http://test") as client:
            for path in [
                "/security/fleet",
                "/security/fleet/hosts/a.example.org",
                "/security/fleet/summary",
                "/security/fleet/notes",
            ]:
                assert (await client.get(path)).status_code == 403, path
            note = {"host": "a.example.org", "fact": "The database publishes no port at all."}
            assert (await client.post("/security/fleet/notes", json=note)).status_code == 403
            assert (await client.put("/security/fleet/notes/1", json=note)).status_code == 403
            assert (await client.delete("/security/fleet/notes/1")).status_code == 403
    finally:
        main.app.dependency_overrides.clear()
