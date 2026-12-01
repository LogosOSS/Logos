"""Security outcomes fail closed and remediation never implies deployment."""

import asyncio
import json
from dataclasses import replace
from datetime import datetime, timezone
from unittest.mock import AsyncMock

import httpx
import pytest
from app import auth, main, security_fleet, security_fleet_assess
from app import security_incidents as incidents
from app import security_store, worker, worker_control
from app.artifacts import fetch_assessment
from app.security_models import AssessmentReport, IncidentInput, RepositoryInput
from app.security_scans import ScanInput, important_findings
from pydantic import ValidationError

SHA = "a" * 40


def report(**overrides):
    return {
        "outcome": "not_affected",
        "commit_sha": SHA,
        "rationale": (
            "The repository contains no PHP runtime or image, " "as confirmed by the complete deployment configuration."
        ),
        "evidence": [
            {
                "path": "docker-compose.yaml",
                "finding": "All service images use Java, Python or nginx; none contains a PHP runtime.",
            }
        ],
        "recommended_action": "No source change is required for this repository.",
        "action": "none",
        **overrides,
    }


@pytest.mark.parametrize("outcome", ["resolved", "mitigated", "fixed", "unknown"])
def test_agent_cannot_claim_operator_outcomes(outcome):
    with pytest.raises(ValidationError):
        AssessmentReport.model_validate(report(outcome=outcome))


def test_not_affected_requires_positive_repository_evidence():
    with pytest.raises(ValidationError):
        AssessmentReport.model_validate(report(evidence=[]))
    with pytest.raises(ValidationError):
        AssessmentReport.model_validate(report(affected_components=["php"]))


def test_patch_must_name_released_version_and_source():
    candidate = report(outcome="fix_available", action="upgrade", affected_components=["nginx"])
    with pytest.raises(ValidationError):
        AssessmentReport.model_validate(candidate)
    assert AssessmentReport.model_validate(
        {**candidate, "patched_version": "1.31.9", "patch_source": "https://nginx.org/en/security_advisories.html"}
    )


def test_shutdown_is_an_operator_recommendation():
    candidate = report(outcome="awaiting_upstream", action="shutdown_system", affected_components=["portal"])
    with pytest.raises(ValidationError):
        AssessmentReport.model_validate(candidate)
    assert AssessmentReport.model_validate({**candidate, "outcome": "action_required"})


@pytest.mark.parametrize(
    "slug", ["https://github.com/org/repo", "org/../repo", "org/repo.git", "org/..", "org/repo?token=x"]
)
def test_repository_scope_is_a_canonical_github_slug(slug):
    with pytest.raises(ValidationError):
        RepositoryInput(repo_slug=slug, verification_command="make check")


def test_low_severity_incidents_are_not_admitted():
    with pytest.raises(ValidationError):
        IncidentInput(
            advisory_id="CVE-2026-12345",
            title="Minor vulnerability",
            severity="medium",
            source_url="https://example.org/advisory",
            summary="A small denial of service issue.",
            importance="This is a routine dependency update.",
        )


def test_unfixed_critical_scan_is_retained_and_noise_excluded():
    body = ScanInput.model_validate(
        {
            "repository_id": 1,
            "image_digest": "sha256:" + "a" * 64,
            "scanned_at": datetime.now(timezone.utc),
            "report": {
                "Results": [
                    {
                        "Target": "service-image",
                        "Vulnerabilities": [
                            {
                                "VulnerabilityID": "CVE-2026-12345",
                                "PkgName": "nginx",
                                "InstalledVersion": "1.0",
                                "Severity": "CRITICAL",
                            },
                            {
                                "VulnerabilityID": "CVE-2026-12346",
                                "PkgName": "libfoo",
                                "InstalledVersion": "1.0",
                                "Severity": "MEDIUM",
                            },
                        ],
                    }
                ]
            },
        }
    )
    findings = important_findings(body)
    assert list(findings) == ["CVE-2026-12345"]
    assert findings["CVE-2026-12345"][0]["fixed_version"] is None


def test_report_is_bound_to_trusted_checkout(tmp_path, monkeypatch):
    artifacts = tmp_path / "artifacts" / "7"
    state = tmp_path / "state" / "7"
    artifacts.mkdir(parents=True)
    state.mkdir(parents=True)
    (artifacts / "security-assessment.json").write_text(json.dumps(report()))
    (state / "checkout_baseline.json").write_text(json.dumps({"checkout_sha": SHA}))
    monkeypatch.setattr(
        incidents,
        "settings",
        replace(incidents.settings, artifact_root=str(artifacts.parent), state_root=str(state.parent)),
    )
    assert incidents.read_report(7).outcome == "not_affected"
    (state / "checkout_baseline.json").write_text(json.dumps({"checkout_sha": "b" * 40}))
    with pytest.raises(ValueError, match="trusted checkout"):
        incidents.read_report(7)


@pytest.mark.parametrize("role", ["app_admin", "app_developer"])
async def test_scan_intake_rejects_non_logos_admin_bearers(role, monkeypatch):
    async def non_admin(request):
        return auth.Principal("u", "u", frozenset({role}))

    monkeypatch.setattr(auth, "current_principal", non_admin)
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=main.app), base_url="http://test") as client:
        response = await client.post("/security/scans/trivy", json={})
    assert response.status_code == 403, response.text


@pytest.mark.parametrize("role", ["app_admin", "app_developer"])
async def test_every_security_endpoint_rejects_non_logos_admins(role):
    main.app.dependency_overrides[auth.current_principal] = lambda: auth.Principal("u", "u", frozenset({role}))
    try:
        async with httpx.AsyncClient(transport=httpx.ASGITransport(app=main.app), base_url="http://test") as client:
            for method, path in [
                ("GET", "/security"),
                ("GET", "/security/assessments/1/events"),
                ("POST", "/security/repositories"),
                ("POST", "/security/incidents"),
                ("POST", "/security/assessments/1/actions"),
            ]:
                response = await client.request(method, path, json={} if method == "POST" else None)
                assert response.status_code == 403, (path, response.text)
    finally:
        main.app.dependency_overrides.clear()


class Result:
    def scalar_one_or_none(self):
        return 1


class Connection:
    def __init__(self):
        self.writes = []

    async def __aenter__(self):
        return self

    async def __aexit__(self, *args):
        pass

    async def execute(self, query, params):
        self.writes.append((str(query), params))
        return Result()

    async def commit(self):
        pass


@pytest.mark.parametrize(
    "state,expected",
    [
        ({"merged": True, "state": "closed"}, "awaiting_deployment"),
        ({"merged": False, "state": "closed"}, "action_required"),
    ],
)
async def test_pr_state_does_not_claim_deployed_fix(monkeypatch, state, expected):
    conn = Connection()
    monkeypatch.setattr(incidents.db, "sessionmaker", lambda: lambda: conn)
    monkeypatch.setattr(incidents.github, "_get", AsyncMock(return_value=state))
    monkeypatch.setattr(security_store, "event", AsyncMock())
    await incidents.reconcile_one(
        {
            "id": 1,
            "status": "pr_open",
            "session_status": "succeeded",
            "report": {},
            "pr_url": "https://github.com/example/repo/pull/3",
            "repo_slug": "example/repo",
            "session_id": 4,
        }
    )
    assert conn.writes[0][1]["status"] == expected
    incidents.github._get.assert_awaited_once_with("/repos/example/repo/pulls/3")


async def test_failed_verification_preserves_draft_without_claiming_success(monkeypatch):
    conn = Connection()
    monkeypatch.setattr(incidents.db, "sessionmaker", lambda: lambda: conn)
    monkeypatch.setattr(security_store, "event", AsyncMock())
    await incidents.reconcile_one(
        {
            "id": 1,
            "status": "remediating",
            "session_status": "failed",
            "report": {},
            "pr_url": None,
            "session_pr_url": "https://github.com/example/repo/pull/4",
            "session_id": 2,
            "session_error": "Compiler verification failed",
        }
    )
    assert conn.writes[0][1]["status"] == "failed"
    assert conn.writes[0][1]["pr"].endswith("/pull/4")


@pytest.mark.parametrize("kind", ["security-analysis", "security-fix", "security-fleet"])
async def test_general_session_retries_cannot_detach_security_work(monkeypatch, kind):
    from app import sessions

    create = AsyncMock()
    watch = AsyncMock()
    monkeypatch.setattr(sessions.db, "create_session", create)
    monkeypatch.setattr(sessions.db, "update_session", watch)
    session = {"trigger_kind": kind, "trigger_ref": "security:1:2", "branch_name": "fix"}
    assert not await sessions.manager._may_try_again(session)
    assert await sessions.manager.take_up_again(session) is None
    await sessions.manager._watch_the_checks(session, SHA)
    create.assert_not_awaited()
    watch.assert_not_awaited()


async def test_upstream_evidence_deduplicates_releases_and_reports_unavailable_sources(monkeypatch):
    async def get(path):
        if path == "/repos/vendor/parser/releases/latest":
            return {
                "tag_name": "1.0.1",
                "published_at": "2026-01-01",
                "html_url": "https://example.org/release",
                "body": "Patched parser",
            }
        if path == "/advisories/GHSA-2345-6789-abcd":
            return {"vulnerabilities": [{"first_patched_version": "1.0.1"}], "withdrawn_at": None}
        raise incidents.github.GitHubError("No releases")

    monkeypatch.setattr(incidents.github, "_get", AsyncMock(side_effect=get))
    snapshot = await incidents.upstream_snapshots(
        {"upstream_repositories": ["vendor/parser"], "source_data": {"ghsa_id": "GHSA-2345-6789-abcd"}},
        {"upstream_repositories": ["vendor/parser", "vendor/runtime"]},
    )
    assert len(snapshot) == 3
    assert snapshot[0]["tag"] == "1.0.1"
    assert snapshot[1]["error"] == "No releases"
    assert snapshot[2]["vulnerabilities"] == [{"first_patched_version": "1.0.1"}]
    incidents.github._get.side_effect = incidents.github.GitHubError("Rate limited")
    assert (await incidents.upstream_snapshots({"source_data": {"ghsa_id": "GHSA-2345-6789-abcd"}}, {}))[0][
        "error"
    ] == "Rate limited"


async def test_active_session_and_invalid_pr_url_do_not_query_github(monkeypatch):
    conn = Connection()
    monkeypatch.setattr(incidents.db, "sessionmaker", lambda: lambda: conn)
    monkeypatch.setattr(incidents.github, "_get", AsyncMock())
    monkeypatch.setattr(security_store, "event", AsyncMock())
    await incidents.reconcile_one({"session_status": "running"})
    assert not conn.writes
    await incidents.reconcile_one(
        {
            "id": 1,
            "session_status": "succeeded",
            "status": "pr_open",
            "report": {},
            "pr_url": "https://evil.invalid/pull/3",
            "repo_slug": "example/app",
            "session_id": 2,
        }
    )
    assert conn.writes[0][1]["status"] == "failed"
    incidents.github._get.assert_not_awaited()


@pytest.mark.parametrize("feeds_enabled", [False, True])
async def test_poller_reconciles_before_feed_updates_and_queues_due_work(monkeypatch, feeds_enabled):
    calls = []

    def step(name, result=None):
        async def call(*args):
            calls.append(name)
            return result

        return call

    monkeypatch.setattr(incidents, "settings", replace(incidents.settings, security_feeds_enabled=feeds_enabled))
    monkeypatch.setattr(incidents, "reconcile", step("reconcile"))
    monkeypatch.setattr(incidents.security_feeds, "poll_feeds", step("feeds"))
    monkeypatch.setattr(incidents, "ensure_assessments", step("ensure"))
    monkeypatch.setattr(incidents, "due_assessments", step("due", [{"id": 1}]))
    monkeypatch.setattr(incidents, "queue_assessment", step("queue"))
    monkeypatch.setattr(security_fleet_assess, "reconcile_fleet", step("reconcile_fleet"))
    monkeypatch.setattr(security_fleet, "sync_assessments", step("sync", 0))
    monkeypatch.setattr(security_fleet_assess, "due_batches", step("due_batches", []))
    monkeypatch.setattr(security_fleet, "cleanup", step("cleanup", {}))
    poller = incidents.SecurityPoller()
    await poller.poll_once()
    assert calls == [
        "reconcile",
        "reconcile_fleet",
        *(["feeds"] if feeds_enabled else []),
        "ensure",
        "due",
        "queue",
        "sync",
        "due_batches",
        "cleanup",
    ]
    monkeypatch.setattr(incidents, "queue_assessment", AsyncMock(side_effect=RuntimeError("database down")))
    with pytest.raises(RuntimeError, match="database down"):
        await poller.poll_once()


async def test_poller_retries_after_failure_and_stops_cleanly(monkeypatch):
    monkeypatch.setattr(incidents, "settings", replace(incidents.settings, security_enabled=True))
    monkeypatch.setattr(incidents, "POLL_SECONDS", 0.001)
    poller = incidents.SecurityPoller()
    recovered = asyncio.Event()
    attempts = 0

    async def poll():
        nonlocal attempts
        attempts += 1
        if attempts == 1:
            raise RuntimeError("feed unavailable")
        assert poller.last_error == "feed unavailable"
        poller._stopping.set()
        recovered.set()

    monkeypatch.setattr(poller, "poll_once", poll)
    await poller.start()
    try:
        await asyncio.wait_for(recovered.wait(), timeout=2)
        await poller._task
        assert poller.last_error == ""
        assert attempts == 2
    finally:
        await poller.stop()
    assert poller._task is None
    monkeypatch.setattr(incidents, "settings", replace(incidents.settings, security_enabled=False))
    await poller.start()
    assert poller._task is None


@pytest.mark.parametrize("command", ["", "   ", "\n\t", "make\x00check", "x" * 4001])
def test_repository_enrollment_requires_a_usable_verification_command(command):
    with pytest.raises(ValidationError):
        RepositoryInput(repo_slug="org/repo", verification_command=command)


def test_repository_enrollment_normalizes_the_verification_command():
    body = RepositoryInput(repo_slug="Org/Repo", verification_command="  make check\n")
    assert body.verification_command == "make check"
    assert body.repo_slug == "org/repo"
    with pytest.raises(ValidationError):
        RepositoryInput(repo_slug="org/repo")


def scan_payload(**extra):
    return {
        "image_digest": "sha256:" + "a" * 64,
        "scanned_at": datetime.now(timezone.utc),
        "report": {"Results": []},
        **extra,
    }


def test_host_scan_requires_no_repository():
    host = ScanInput.model_validate(scan_payload(image_digest=None, host="app01.example.org"))
    assert host.host == "app01.example.org" and host.repository_id is None
    with pytest.raises(ValidationError):
        ScanInput.model_validate(scan_payload(image_digest=None, host="app01.example.org", repository_id=1))


@pytest.mark.parametrize("extra", [{"image_digest": None}, {"host": "app01.example.org"}])
def test_scan_target_is_exactly_one(extra):
    with pytest.raises(ValidationError):
        ScanInput.model_validate(scan_payload(**extra))


def test_fleet_ids_and_severities_are_accepted_and_bounded():
    def vuln(**extra):
        return {"VulnerabilityID": "DLA-1234-1", "PkgName": "p", "InstalledVersion": "1", "Severity": "low", **extra}

    def report(vulns):
        return scan_payload(report={"Results": [{"Target": "t", "Vulnerabilities": vulns}]})

    parsed = ScanInput.model_validate(report([vuln()]))
    assert parsed.report.results[0].vulnerabilities[0].severity == "LOW"
    for bad in ({"VulnerabilityID": "-x"}, {"VulnerabilityID": "a b"}, {"Severity": "BOGUS"}):
        with pytest.raises(ValidationError):
            ScanInput.model_validate(report([vuln(**bad)]))
    many = {"Target": "t", "Vulnerabilities": [vuln(PkgName=f"p{i}") for i in range(5000)]}
    with pytest.raises(ValidationError):
        ScanInput.model_validate(scan_payload(report={"Results": [many] * 5}))


async def test_ingest_key_may_post_scans_but_not_incidents():
    principal = auth.Principal("key:7", "key:7", frozenset({"security_ingest"}))
    main.app.dependency_overrides[auth.require_security_ingest] = lambda: principal
    main.app.dependency_overrides[auth.current_principal] = lambda: principal
    try:
        async with httpx.AsyncClient(transport=httpx.ASGITransport(app=main.app), base_url="http://test") as client:
            scan = await client.post("/security/scans/trivy", json={}, headers={"content-length": "2"})
            assert scan.status_code == 422
            assert (await client.post("/security/incidents", json={})).status_code == 403
    finally:
        main.app.dependency_overrides.clear()


async def test_remote_assessment_uses_its_workers_checkout_and_defers_when_disconnected(tmp_path, monkeypatch):
    from fastapi import HTTPException

    artifacts = tmp_path / "artifacts" / "7"
    state = tmp_path / "state" / "7"
    artifacts.mkdir(parents=True)
    state.mkdir(parents=True)
    (artifacts / "security-assessment.json").write_text(json.dumps(report()))
    (state / "checkout_baseline.json").write_text(json.dumps({"checkout_sha": SHA}))
    monkeypatch.setattr(
        worker, "settings", replace(worker.settings, artifact_root=str(artifacts.parent), state_root=str(state.parent))
    )

    async def dispatch(owner, operation, **arguments):
        assert owner == "dev-runner"
        return await worker._execute(operation, arguments)

    monkeypatch.setattr(worker_control, "call", dispatch)
    proof = await fetch_assessment("dev-runner", 7, "incident", True)
    assert incidents.read_report(7, proof).outcome == "not_affected"
    proof["checkout_sha"] = "b" * 40
    with pytest.raises(ValueError, match="trusted checkout"):
        incidents.read_report(7, proof)
    with pytest.raises(ValueError, match="Missing or invalid"):
        await fetch_assessment("dev-runner", 99, "incident", True)
    with pytest.raises(ValueError):
        await fetch_assessment("dev-runner", 7, "../checkout_baseline.json", False)

    monkeypatch.setattr(worker_control, "call", AsyncMock(side_effect=HTTPException(503)))
    row = {
        "session_status": "succeeded",
        "worker_id": "dev-runner",
        "session_id": 7,
        "status": "analyzing",
        "report": None,
        "pr_url": None,
    }
    with pytest.raises(HTTPException) as unavailable:
        await incidents.reconcile_one(row)
    assert unavailable.value.status_code == 503
