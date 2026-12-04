from unittest.mock import AsyncMock, Mock

import pytest
from app import docker_engine, sessions, worker_runtime
from app.schemas import SessionStatus


def test_installation_survives_restart_and_fences_overlapping_or_wrong_workers(monkeypatch, tmp_path):
    monkeypatch.setenv("LOGOS_AGENT_IDENTITY_DIR", str(tmp_path))
    core = "https://dev.example/api/agent"
    with worker_runtime.identity_lock(core, "dev-agent") as first:
        assert worker_runtime.installation_id() == first
        with pytest.raises(RuntimeError, match="another runner"):
            with worker_runtime.identity_lock(core, "dev-agent"):
                pytest.fail("overlapping runner")
    with worker_runtime.identity_lock(core + "/", "dev-agent") as second:
        assert second == first
    for url, name in [(core, "other"), ("https://prod.example/api/agent", "dev-agent")]:
        with pytest.raises(RuntimeError, match="belongs to a different"):
            with worker_runtime.identity_lock(url, name):
                pytest.fail("foreign identity")


async def test_engine_and_installation_must_agree_in_both_directions(monkeypatch, tmp_path):
    monkeypatch.setenv("LOGOS_AGENT_IDENTITY_DIR", str(tmp_path))
    monkeypatch.setattr(docker_engine, "ensure_volume", AsyncMock())
    inspect = AsyncMock()
    monkeypatch.setattr(docker_engine, "inspect_volume", inspect)
    info = AsyncMock(return_value=Mock(json=lambda: {"ID": "engine-A"}))
    monkeypatch.setattr(docker_engine, "_request", info)
    with worker_runtime.identity_lock("https://dev.example/api/agent", "dev-agent"):
        inspect.return_value = {"Labels": worker_runtime.container_labels()}
        await worker_runtime.bind_engine()
        await worker_runtime.bind_engine()
        info.return_value = Mock(json=lambda: {"ID": "engine-B"})
        with pytest.raises(RuntimeError, match="bound to another Docker engine"):
            await worker_runtime.bind_engine()
        inspect.return_value = {"Labels": {"logos.agent.worker-installation": "foreign"}}
        with pytest.raises(RuntimeError, match="another agent worker"):
            await worker_runtime.bind_engine()


@pytest.mark.parametrize("could_have_started", [False, True])
async def test_recover_committed_claim_only_if_no_agent_was_launched(monkeypatch, tmp_path, could_have_started):
    row = {"id": 13, "workspace_name": "sample"}
    monkeypatch.setattr(sessions.worker_runtime, "active", lambda: True)
    monkeypatch.setattr(sessions, "state_dir", lambda _: tmp_path)
    if could_have_started:
        (tmp_path / "agent-create-intent").touch()
    monkeypatch.setattr(sessions.docker_engine, "list_managed_containers", AsyncMock(return_value=[]))
    monkeypatch.setattr(
        sessions.db,
        "sessions_in_status",
        AsyncMock(side_effect=lambda state: [row] if state == SessionStatus.STARTING else []),
    )
    monkeypatch.setattr(sessions.model_policy, "refresh", AsyncMock())
    manager = sessions.SessionManager()
    start, settle = AsyncMock(), AsyncMock()
    monkeypatch.setattr(manager, "_launch", start)
    monkeypatch.setattr(manager, "_settle", settle)
    await manager._reconcile()
    if could_have_started:
        start.assert_not_awaited()
        settle.assert_awaited_once_with(13, exit_code=None, error="container vanished during restart")
    else:
        start.assert_awaited_once_with(row)
        settle.assert_not_awaited()
