"""Verify the worker identity at the HTTP boundary and repository grants at the core."""

import hashlib
import json
import os
from dataclasses import replace
from unittest.mock import AsyncMock
from uuid import uuid4

import httpx
import pytest
from app import analysis_ingest, db, main, repo_credentials, worker_rpc
from sqlalchemy import text
from tests import test_repository_sandbox_database

database = test_repository_sandbox_database.database


@pytest.mark.skipif(not os.getenv("SECURITY_TEST_DATABASE_URL"), reason="PostgreSQL integration URL not set")
async def test_worker_must_drain_enroll_and_keep_its_bound_key_and_installation(database, monkeypatch, tmp_path):
    worker = "runner-dev"
    key = uuid4().hex
    credentials = tmp_path / "worker-credentials.json"
    credentials.write_text(json.dumps({worker: hashlib.sha256(key.encode()).hexdigest()}))
    monkeypatch.setenv("LOGOS_AGENT_WORKER_KEYS_FILE", str(credentials))
    monkeypatch.setenv("LOGOS_AGENT_ENVIRONMENT", "dev")
    headers = {
        "Authorization": f"Bearer {key}",
        "X-Logos-Environment": "dev",
        "X-Logos-Worker": worker,
        "X-Logos-Installation": str(uuid4()),
    }
    heartbeat = {"ready": True, "resources": {"max_parallel": 1, "session_memory_mb": 512, "budget_mb": 1024}}
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=main.app), base_url="https://dev/worker/v1/", headers=headers
    ) as client:

        async def read_running(**overrides):
            return await client.post("store/sessions_in_status", json={"status": "running"}, headers=overrides)

        assert (await read_running()).status_code == 409
        assert (await read_running(**{"X-Logos-Installation": "malformed"})).status_code == 401
        async with database.begin() as conn:
            await conn.execute(text("INSERT INTO agent_sessions (workspace_id, status) VALUES (1, 'running')"))
        assert (await client.post("heartbeat", json=heartbeat)).status_code == 409
        assert (await read_running()).status_code == 409
        async with database.begin() as conn:
            await conn.execute(text("UPDATE agent_sessions SET status = 'succeeded'"))
        assert (await client.post("heartbeat", json=heartbeat)).status_code == 200
        assert (await read_running()).json() == []
        other_installation = {"X-Logos-Installation": str(uuid4())}
        assert (await read_running(**other_installation)).status_code == 409
        assert (await client.post("heartbeat", headers=other_installation, json=heartbeat)).status_code == 409
        assert (await read_running(**{"X-Logos-Environment": "prod"})).status_code == 401
        assert (await client.post("store/get_workspace", json={"workspace_id": 1})).status_code == 404

        replacement = uuid4().hex
        credentials.write_text(json.dumps({worker: hashlib.sha256(replacement.encode()).hexdigest()}))
        assert (await read_running()).status_code == 401
        assert (await read_running(Authorization=f"Bearer {replacement}")).status_code == 200
        credentials.write_text("{}")
        assert (await read_running(Authorization=f"Bearer {replacement}")).status_code == 401


@pytest.mark.parametrize(
    "changes,permitted",
    [
        ({}, True),
        ({"status": "running"}, False),
        ({"trigger_kind": "manual"}, False),
        ({"no_push": False}, False),
        ({"team_repository_id": None}, False),
        ({"repo_slug": None}, False),
    ],
)
async def test_checkout_key_uses_only_the_read_only_starting_sessions_link(monkeypatch, changes, permitted):
    session = {
        "status": "starting",
        "trigger_kind": "analysis",
        "no_push": True,
        "team_repository_id": 7,
        "repo_slug": "private/repo",
        **changes,
    }
    monkeypatch.setattr(db, "get_session", AsyncMock(return_value=session))
    decrypt = AsyncMock(return_value="test-deploy-key")
    monkeypatch.setattr(repo_credentials, "load_deploy_key_pem", decrypt)
    key = await repo_credentials.analysis_checkout_key(37)
    if permitted:
        assert key == "test-deploy-key"
        decrypt.assert_awaited_once_with(7, repo_slug="private/repo")
    else:
        assert key is None
        decrypt.assert_not_awaited()


FLEET_LINK = {"id": 7, "repo_slug": "Example-Org/Fleet-Config"}


@pytest.mark.parametrize(
    "changes,link,permitted",
    [
        ({}, FLEET_LINK, True),
        ({"status": "running"}, FLEET_LINK, False),
        ({"trigger_kind": "analysis"}, FLEET_LINK, False),
        ({"no_push": False}, FLEET_LINK, False),
        ({"team_repository_id": None}, FLEET_LINK, False),
        ({"team_repository_id": 8}, FLEET_LINK, False),
        ({"repo_slug": "example-org/other"}, FLEET_LINK, False),
        ({}, None, False),
    ],
)
async def test_fleet_key_serves_only_the_current_configuration_link(monkeypatch, changes, link, permitted):
    from app import security_fleet_config

    session = {
        "status": "starting",
        "trigger_kind": "security-fleet",
        "no_push": True,
        "team_repository_id": 7,
        "repo_slug": "example-org/fleet-config",
        **changes,
    }
    monkeypatch.setattr(db, "get_session", AsyncMock(return_value=session))
    monkeypatch.setattr(security_fleet_config, "current_link", AsyncMock(return_value=link))
    decrypt = AsyncMock(return_value="test-deploy-key")
    monkeypatch.setattr(repo_credentials, "load_deploy_key_pem", decrypt)
    key = await repo_credentials.fleet_configuration_key(37)
    if permitted:
        assert key == "test-deploy-key"
        decrypt.assert_awaited_once_with(7, repo_slug="example-org/fleet-config")
    else:
        assert key is None
        decrypt.assert_not_awaited()


async def test_worker_analysis_submission_uses_core_owned_session_metadata(monkeypatch, tmp_path):
    session_id = 17
    payload = {"commit_sha": "a" * 40, "workflows": []}
    monkeypatch.setattr(analysis_ingest, "settings", replace(analysis_ingest.settings, artifact_root=str(tmp_path)))
    path = analysis_ingest.artifact_analysis_path(session_id)
    path.parent.mkdir()
    path.write_text(json.dumps(payload))
    submit = AsyncMock()
    with monkeypatch.context() as worker:
        worker.setattr(worker_rpc, "enabled", True)
        worker.setattr(worker_rpc, "call", submit)
        await analysis_ingest.ingest_session(
            {"id": session_id, "team_repository_id": 99}, trusted_sha=payload["commit_sha"]
        )
    operation, arguments = submit.await_args.args
    assert operation == "submit_analysis"
    assert arguments == {"session_id": session_id, "payload": payload, "trusted_sha": payload["commit_sha"]}

    trusted = {"id": session_id, "team_repository_id": 7, "trigger_kind": "analysis", "no_push": True}
    load = AsyncMock(return_value=trusted)
    monkeypatch.setattr(db, "get_session", load)
    ingest = AsyncMock()
    monkeypatch.setattr(analysis_ingest, "ingest_document", ingest)
    await analysis_ingest.submit_analysis(**arguments)
    load.assert_awaited_once_with(session_id)
    ingest.assert_awaited_once_with(trusted, payload, payload["commit_sha"])
    for session in (None, {**trusted, "no_push": False}, {**trusted, "trigger_kind": "manual"}):
        load.return_value = session
        with pytest.raises(ValueError, match="read-only analysis"):
            await analysis_ingest.submit_analysis(**arguments)
    assert ingest.await_count == 1
