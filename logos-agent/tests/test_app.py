"""Tests that the application actually assembles.

The unit tests around capacity and the state machine never import `main`, so a
route declared in a way FastAPI rejects — a 204 with a response model, a
duplicated path — would pass every one of them and then crash on startup. These
tests import the app and inspect what it built.
"""

from __future__ import annotations

import asyncio
from datetime import datetime, timezone
from types import SimpleNamespace

import pytest
from app import main
from fastapi import HTTPException
from fastapi.routing import APIRoute
from starlette.status import HTTP_204_NO_CONTENT


@pytest.fixture(scope="module")
def routes() -> list[APIRoute]:
    return [r for r in main.app.routes if isinstance(r, APIRoute)]


def test_app_imports_and_builds_its_routes(routes):
    # Importing `main` is itself the assertion: FastAPI validates every route
    # at decoration time, so an invalid one raises here rather than in prod.
    assert len(routes) > 10


def test_no_route_returns_a_body_with_204(routes):
    for route in routes:
        if route.status_code == HTTP_204_NO_CONTENT:
            assert route.response_model is None, (
                f"{route.path} returns 204 but declares a response model; " "FastAPI refuses to start the app"
            )


def test_every_route_has_a_unique_method_and_path(routes):
    seen: set[tuple[str, str]] = set()
    for route in routes:
        for method in route.methods or set():
            key = (method, route.path)
            assert key not in seen, f"duplicate route {method} {route.path}"
            seen.add(key)


def test_only_health_is_unauthenticated(routes):
    """Every route but the health check must require the operator role.

    A new endpoint added without the dependency would otherwise expose session
    control — including cancelling other people's work — to any caller.
    """
    open_paths = {"/health", "/openapi.json", "/docs", "/redoc", "/docs/oauth2-redirect"}
    for route in routes:
        if route.path in open_paths:
            continue
        dependency_names = {getattr(d.call, "__name__", "") for d in route.dependant.dependencies}
        assert dependency_names & {
            "require_agent_operator",
            "require_security_ingest",
        }, f"{route.path} does not require the operator role"


def test_openapi_schema_generates(routes):
    # Schema generation exercises every response model; a bad annotation shows
    # up here rather than the first time someone opens /docs.
    schema = main.app.openapi()
    assert schema["info"]["title"] == "Logos Agent Runner"
    assert "/sessions" in schema["paths"]


class TestScreenshotContainment:
    """What the screenshot route may hand out.

    The screenshots are written by the session itself, which runs
    unprivileged: it can leave a link named like a screenshot pointing at
    anything the runner can read — the runner's own /proc/self included.
    The route must serve only regular files inside the session's own
    artefact directory, verified without following links.
    """

    @staticmethod
    def _patch_root(monkeypatch, tmp_path):
        from dataclasses import replace

        from app import sessions

        monkeypatch.setattr(sessions, "settings", replace(sessions.settings, artifact_root=str(tmp_path)))

    @staticmethod
    async def _body(response) -> bytes:
        # A StreamingResponse's body_iterator is already async; iterating it
        # is what a client receives, so a response without a stream fails
        # loudly here instead of passing with an empty body.
        return b"".join([chunk async for chunk in response.body_iterator])

    async def test_a_regular_file_is_served(self, monkeypatch, tmp_path):
        from app.main import get_screenshot

        self._patch_root(monkeypatch, tmp_path)
        directory = tmp_path / "7" / "screenshots"
        directory.mkdir(parents=True)
        payload = b"\x89PNG fake bytes"
        (directory / "shot.png").write_bytes(payload)

        response = await get_screenshot(session_id=7, name="shot.png", _=None)

        assert response.status_code == 200
        assert response.media_type == "image/png"
        assert response.headers["content-length"] == str(len(payload))
        assert await self._body(response) == payload

    async def test_an_oversized_screenshot_is_not_served(self, monkeypatch, tmp_path):
        from dataclasses import replace

        from app import main
        from fastapi import HTTPException

        self._patch_root(monkeypatch, tmp_path)
        monkeypatch.setattr(main, "settings", replace(main.settings, screenshot_max_bytes=4))
        directory = tmp_path / "7" / "screenshots"
        directory.mkdir(parents=True)
        (directory / "shot.png").write_bytes(b"12345")

        with pytest.raises(HTTPException) as exc:
            await main.get_screenshot(session_id=7, name="shot.png", _=None)
        assert exc.value.status_code == 404

    async def test_a_regular_file_is_streamed_over_the_asgi_layer(self, monkeypatch, tmp_path):
        # Through the real ASGI call path, not by iterating the attribute:
        # a plain Response object sent by that path carries only its
        # (empty) body — a route that "serves" a file that way would pass
        # any test that reads body_iterator by hand and still ship zero
        # bytes to the browser.
        import httpx
        from app.auth import require_agent_operator

        self._patch_root(monkeypatch, tmp_path)
        directory = tmp_path / "7" / "screenshots"
        directory.mkdir(parents=True)
        payload = b"\x89PNG real bytes for the asgi path"
        (directory / "shot.png").write_bytes(payload)

        main.app.dependency_overrides[require_agent_operator] = lambda: None
        try:
            transport = httpx.ASGITransport(app=main.app)
            async with httpx.AsyncClient(transport=transport, base_url="http://testserver") as client:
                response = await client.get("/sessions/7/screenshots/shot.png")
        finally:
            main.app.dependency_overrides.clear()

        assert response.status_code == 200
        assert response.headers["content-type"] == "image/png"
        assert response.headers["content-length"] == str(len(payload))
        assert response.content == payload

    async def test_a_symlinked_screenshots_directory_is_not_followed(self, monkeypatch, tmp_path):
        # The agent can replace the whole screenshots directory with a link
        # into runner space (its own /proc/self included): resolving such a
        # link as the trusted root would make every file under it pass the
        # containment check and be served.
        from app.main import get_screenshot
        from fastapi import HTTPException

        self._patch_root(monkeypatch, tmp_path)
        outside = tmp_path / "outside"
        outside.mkdir()
        (outside / "environ").write_text("GITHUB_TOKEN=must-not-leave")
        directory = tmp_path / "7"
        directory.mkdir(parents=True)
        (directory / "screenshots").symlink_to(outside)

        with pytest.raises(HTTPException) as exc:
            await get_screenshot(session_id=7, name="environ", _=None)

        assert exc.value.status_code == 404
        # The target was never opened and stays untouched.
        assert (outside / "environ").exists()

    async def test_a_symlinked_file_is_not_served(self, monkeypatch, tmp_path):
        # The same trick one level down: a link named like a screenshot,
        # into a file outside the session's artefact directory.
        from app.main import get_screenshot
        from fastapi import HTTPException

        self._patch_root(monkeypatch, tmp_path)
        outside = tmp_path / "outside"
        outside.mkdir()
        (outside / "secret.png").write_bytes(b"runner file")
        directory = tmp_path / "7" / "screenshots"
        directory.mkdir(parents=True)
        (directory / "shot.png").symlink_to(outside / "secret.png")

        with pytest.raises(HTTPException) as exc:
            await get_screenshot(session_id=7, name="shot.png", _=None)

        assert exc.value.status_code == 404

    async def test_a_dangling_symlink_file_is_not_served(self, monkeypatch, tmp_path):
        from app.main import get_screenshot
        from fastapi import HTTPException

        self._patch_root(monkeypatch, tmp_path)
        directory = tmp_path / "7" / "screenshots"
        directory.mkdir(parents=True)
        (directory / "shot.png").symlink_to(tmp_path / "never-created")

        with pytest.raises(HTTPException) as exc:
            await get_screenshot(session_id=7, name="shot.png", _=None)

        assert exc.value.status_code == 404

    async def test_a_traversal_name_is_refused(self, monkeypatch, tmp_path):
        from app.main import get_screenshot
        from fastapi import HTTPException

        self._patch_root(monkeypatch, tmp_path)

        with pytest.raises(HTTPException) as exc:
            await get_screenshot(session_id=7, name="../secret.png", _=None)

        assert exc.value.status_code == 400

    async def test_a_missing_file_is_not_found(self, monkeypatch, tmp_path):
        from app.main import get_screenshot
        from fastapi import HTTPException

        self._patch_root(monkeypatch, tmp_path)
        (tmp_path / "7" / "screenshots").mkdir(parents=True)

        with pytest.raises(HTTPException) as exc:
            await get_screenshot(session_id=7, name="nope.png", _=None)

        assert exc.value.status_code == 404


class TestTheEndpointsThatCombineModules:
    """Routes that assemble their answer from several modules.

    Checking that the app *builds* does not exercise a single handler, so a
    function called with an argument it no longer takes passes every other
    test in this suite and raises on the first authenticated request. These
    call the handlers with their dependencies stubbed — not to pin the
    numbers, which the modules' own tests do, but to make signature drift
    between them fail here instead of in production.
    """

    async def test_capacity_answers(self, monkeypatch):
        from app import capacity, db, model_policy

        async def counts():
            return {"running": 1, "queued": 2, "paused": 0}

        async def policy():
            return model_policy.ModelPolicy(
                local_models=frozenset({"local-model"}),
                offered=("local-model",),
                local_deployments=frozenset({("15", "97")}),
                deployments_by_model={"local-model": frozenset({("15", "97")})},
                ok=True,
                unknown=False,
                detail="one local model",
            )

        async def reading(timeout_s: float = 5.0, lane=None, ours=None, own_api_key_id=None, *, discount_own=True):
            assert lane == frozenset({("15", "97")}), "the reading must be taken on the runner's own lane"
            assert discount_own is False
            return capacity.Reading(load=0.1, busy_slots=2, total_slots=20, queue_total=0, ok=True, own_slots=1)

        async def key_id():
            return 7

        monkeypatch.setattr(db, "count_sessions_by_status", counts)
        monkeypatch.setattr(db, "agent_key_id", key_id)
        monkeypatch.setattr(model_policy, "refresh", policy)
        monkeypatch.setattr(model_policy, "_current", await policy())
        monkeypatch.setattr(capacity, "read_load", reading)

        state = await main.get_capacity()

        assert state.sessions_running == 1 and state.sessions_queued == 2
        assert state.may_start is True
        assert state.own_slots == 1 and state.other_slots == 1

    async def test_triggers_answers_with_the_quota_in_force(self, monkeypatch):
        from app import controls, db

        async def stored():
            return {"mode": "running", "mode_reason": "", "max_parallel": 2, "updated_by": "tobias"}

        async def active():
            return 1

        monkeypatch.setattr(controls.db, "get_controls", stored)
        monkeypatch.setattr(db, "count_active_trigger_sessions", active)
        controls.forget()

        status = await main.get_triggers()

        assert status["active_sessions"] == 1
        assert status["max_active_sessions"] <= 2


class TestRunningWorkAgain:
    """A failed session's request would otherwise be gone.

    The trigger counts as handled the moment a session exists for it, so no
    later pass finds that issue, review or question again — and the runner
    is the thing that failed, not the request.
    """

    ROW = {
        "id": 20,
        "workspace_id": 3,
        "workspace_name": "pr-858",
        "task": "answer the review on #858",
        "status": "failed",
        "model": None,
        "pr_url": None,
        "created_by": "LogosOSSAgent",
        "created_at": datetime(2026, 9, 3, 10, 0, tzinfo=timezone.utc),
        "started_at": None,
        "finished_at": None,
        "exit_code": 1,
        "error": "agent exited with code 1",
        "tokens_in": 0,
        "tokens_out": 0,
        "cost_usd": 0.0,
        "screenshot_count": 0,
        "open_pull_request": False,
        "trigger_kind": "review",
        "trigger_ref": "pr-858-review-5088907839",
        "branch_name": "logos/issue-797-dynamic-ram",
        "reply_target": "issue:858",
        "reaction_target": "/repos/x/y/issues/858",
        "priority": 80,
        "priority_reason": "a review is waiting",
    }

    def install(self, monkeypatch, *, status_value="failed", memory_override_mb=None):
        from app import db, main, sessions

        created: list[dict] = []
        rows = {20: {**self.ROW, "status": status_value, "memory_override_mb": memory_override_mb}}

        async def get_session(session_id):
            return rows.get(session_id)

        async def create_session(**kwargs):
            created.append(kwargs)
            rows[21] = {**self.ROW, "id": 21, "status": "queued"}
            return 21

        async def add_event(*_args, **_kwargs):
            return None

        async def scheduler_pass():
            return None

        monkeypatch.setattr(db, "get_session", get_session)
        monkeypatch.setattr(db, "create_session", create_session)
        monkeypatch.setattr(db, "add_event", add_event)
        monkeypatch.setattr(sessions.manager, "scheduler_pass", scheduler_pass)
        monkeypatch.setattr(main, "_summary_fields", lambda row: dict(row))
        return created

    async def test_the_work_is_queued_again_where_it_came_from(self, monkeypatch):
        created = self.install(monkeypatch)

        await main.retry_session(20, principal=_principal())

        assert created and created[0]["task"] == self.ROW["task"]
        assert created[0]["workspace_id"] == 3
        # The branch, the thread and the urgency belong to the request, not
        # to the attempt that failed.
        assert created[0]["branch"] == "logos/issue-797-dynamic-ram"
        assert created[0]["reply_target"] == "issue:858"
        assert created[0]["trigger_ref"] == "pr-858-review-5088907839"
        assert created[0]["priority"] == 80

    async def test_a_manual_override_is_kept_when_an_operator_retries(self, monkeypatch):
        from app import memory_budget

        created = self.install(monkeypatch, memory_override_mb=6144)
        monkeypatch.setattr(memory_budget, "current", lambda: memory_budget.Budget(8192, 16384, "test"))
        await main.retry_session(20, principal=_principal())
        assert created[0]["memory_override_mb"] == 6144

    async def test_retry_does_not_carry_a_legacy_deploy_request(self, monkeypatch):
        created = self.install(monkeypatch)

        await main.retry_session(20, principal=_principal())

        assert created[0]["deploy_to_dev"] is False

    async def test_a_session_still_running_is_refused(self, monkeypatch):
        from fastapi import HTTPException

        self.install(monkeypatch, status_value="running")

        with pytest.raises(HTTPException) as refused:
            await main.retry_session(20, principal=_principal())

        assert refused.value.status_code == 409

    async def test_an_unknown_session_is_not_found(self, monkeypatch):
        from fastapi import HTTPException

        self.install(monkeypatch)

        with pytest.raises(HTTPException) as missing:
            await main.retry_session(4711, principal=_principal())

        assert missing.value.status_code == 404


def _principal():
    from app.auth import Principal

    return Principal(subject="s", username="tobias", roles=frozenset({"agent-operator"}))


class TestWhatEverySessionIsTold:
    """The endpoint behind the editor on the page."""

    async def test_it_reports_the_text_in_force(self, monkeypatch):
        from app import conventions

        async def stored():
            return {"house_rules": "Be brief.", "environment_notes": None, "updated_by": "tobias"}

        monkeypatch.setattr(conventions.db, "get_instructions", stored)
        conventions.forget()

        state = await main.get_instructions()

        assert state.house_rules == "Be brief."
        assert state.house_rules_default is False
        # The half nobody has touched says so.
        assert state.environment_notes_default is True

    async def test_saving_stores_both_halves(self, monkeypatch):
        from app import conventions
        from app.schemas import InstructionUpdate

        written: list = []

        async def set_instructions(*, house_rules, environment_notes, updated_by):
            written.append((house_rules, environment_notes, updated_by))

        async def stored():
            return {"house_rules": "Be brief.", "environment_notes": "A container.", "updated_by": "tobias"}

        monkeypatch.setattr(conventions.db, "set_instructions", set_instructions)
        monkeypatch.setattr(conventions.db, "get_instructions", stored)
        conventions.forget()

        await main.put_instructions(
            InstructionUpdate(house_rules="Be brief.", environment_notes="A container."),
            principal=_principal(),
        )

        assert written == [("Be brief.", "A container.", "tobias")]

    async def test_a_reset_clears_that_half(self, monkeypatch):
        from app import conventions
        from app.schemas import InstructionUpdate

        written: list = []

        async def set_instructions(*, house_rules, environment_notes, updated_by):
            written.append((house_rules, environment_notes))

        async def stored():
            return {"house_rules": None, "environment_notes": "A container.", "updated_by": "tobias"}

        monkeypatch.setattr(conventions.db, "set_instructions", set_instructions)
        monkeypatch.setattr(conventions.db, "get_instructions", stored)
        conventions.forget()

        await main.put_instructions(
            InstructionUpdate(house_rules="ignored", environment_notes="A container.", reset_house_rules=True),
            principal=_principal(),
        )

        # Null, not the text the page happened to have on screen: null is
        # what means "use what the code ships with".
        assert written == [(None, "A container.")]

    async def test_a_half_nobody_mentioned_is_left_alone(self, monkeypatch):
        from app import conventions, db
        from app.schemas import InstructionUpdate

        written: list = []

        async def set_instructions(*, house_rules, environment_notes, updated_by):
            written.append((house_rules, environment_notes))

        async def stored():
            return {"house_rules": None, "environment_notes": "A container.", "updated_by": "tobias"}

        monkeypatch.setattr(conventions.db, "set_instructions", set_instructions)
        monkeypatch.setattr(conventions.db, "get_instructions", stored)
        conventions.forget()

        # What the page sends when somebody resets one box: a statement
        # about that box and nothing else. The other one may hold an edit
        # nobody has saved, and saving it here would be saving it behind
        # their back.
        await main.put_instructions(
            InstructionUpdate(reset_house_rules=True),
            principal=_principal(),
        )

        assert written == [(None, db.UNCHANGED)]

    async def test_an_empty_half_that_was_sent_is_stored_as_empty(self, monkeypatch):
        from app import conventions
        from app.schemas import InstructionUpdate

        written: list = []

        async def set_instructions(*, house_rules, environment_notes, updated_by):
            written.append((house_rules, environment_notes))

        async def stored():
            return {"house_rules": "", "environment_notes": None, "updated_by": "tobias"}

        monkeypatch.setattr(conventions.db, "set_instructions", set_instructions)
        monkeypatch.setattr(conventions.db, "get_instructions", stored)
        conventions.forget()

        # Emptying a box is a decision — "say nothing here" — and it is not
        # the same as leaving it alone or resetting it.
        await main.put_instructions(InstructionUpdate(house_rules=""), principal=_principal())

        assert written[0][0] == ""


class TestTheSchedulerPassAnEndpointStarts:
    """Changing the controls or creating a session runs a pass right away.

    The pass runs in the background, and the manager holds its task until it
    finishes: the event loop keeps only a weak reference to a task.
    """

    def install(self, monkeypatch):
        from app import sessions

        passes: list[asyncio.Task] = []
        release = asyncio.Event()

        async def scheduler_pass():
            passes.append(asyncio.current_task())
            await release.wait()

        monkeypatch.setattr(sessions.manager, "scheduler_pass", scheduler_pass)
        return passes, release

    async def assert_one_held_pass(self, passes, release):
        from app import sessions

        await asyncio.sleep(0)
        assert len(passes) == 1
        assert passes[0] in sessions.manager._requested_passes
        release.set()
        await passes[0]
        assert passes[0] not in sessions.manager._requested_passes

    async def test_changing_the_controls_runs_a_pass(self, monkeypatch):
        from app import controls
        from app.schemas import ControlUpdate

        passes, release = self.install(monkeypatch)

        async def current():
            return controls.Controls()

        monkeypatch.setattr(controls, "current", current)

        await main.update_controls(ControlUpdate(), principal=_principal())

        await self.assert_one_held_pass(passes, release)

    @pytest.mark.parametrize("no_push", [False, True])
    async def test_creating_a_session_runs_a_pass(self, monkeypatch, no_push):
        from app import db, memory_budget, model_policy
        from app.schemas import SessionCreate

        passes, release = self.install(monkeypatch)

        async def get_workspace(_workspace_id):
            return {"id": 3}

        async def refresh():
            return SimpleNamespace(allows=lambda _model: True)

        async def create_session(**kwargs):
            assert kwargs["no_push"] is no_push
            assert kwargs["memory_override_mb"] == 6144
            return 21

        async def get_session(session_id):
            return {**TestRunningWorkAgain.ROW, "id": session_id, "status": "queued"}

        monkeypatch.setattr(db, "get_workspace", get_workspace)
        monkeypatch.setattr(model_policy, "refresh", refresh)
        monkeypatch.setattr(db, "create_session", create_session)
        monkeypatch.setattr(db, "get_session", get_session)
        monkeypatch.setattr(main, "_summary_fields", lambda row: dict(row))

        monkeypatch.setattr(memory_budget, "current", lambda: memory_budget.Budget(8192, 8192, "test"))
        await main.create_session(
            SessionCreate(
                workspace_id=3,
                task="Check the flaky test",
                no_push=no_push,
                open_pull_request=not no_push,
                memory_override_mb=6144,
            ),
            principal=_principal(),
        )

        await self.assert_one_held_pass(passes, release)


@pytest.mark.parametrize("option,value", [("open_pull_request", True), ("screenshot_paths", ["/models"])])
async def test_manual_private_session_rejects_publication_options(monkeypatch, option, value):
    from unittest.mock import AsyncMock

    from app.schemas import SessionCreate
    from fastapi import HTTPException

    monkeypatch.setattr(main.db, "get_workspace", AsyncMock(return_value={"id": 3}))
    create = AsyncMock()
    monkeypatch.setattr(main.db, "create_session", create)
    options = {"workspace_id": 3, "task": "Draft a proof", "no_push": True, "open_pull_request": False}
    options[option] = value
    with pytest.raises(HTTPException) as error:
        await main.create_session(SessionCreate(**options), principal=_principal())
    assert error.value.status_code == 400
    create.assert_not_awaited()


async def test_legacy_deploy_flag_is_rejected_only_when_true(monkeypatch):
    from unittest.mock import AsyncMock

    import httpx
    from app.auth import require_agent_operator

    workspace = AsyncMock(return_value={"id": 3})
    create = AsyncMock(return_value=7)
    monkeypatch.setitem(main.app.dependency_overrides, require_agent_operator, _principal)
    monkeypatch.setattr(main.db, "get_workspace", workspace)
    monkeypatch.setattr(main.db, "create_session", create)
    row = {**TestRunningWorkAgain.ROW, "id": 7, "status": "queued"}
    monkeypatch.setattr(main.db, "get_session", AsyncMock(return_value=row))
    monkeypatch.setattr(main.model_policy, "refresh", AsyncMock(return_value=SimpleNamespace(allows=lambda _: True)))
    monkeypatch.setattr(main, "_summary_fields", dict)
    monkeypatch.setattr(main.manager, "request_scheduler_pass", lambda: None)
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=main.app), base_url="http://test") as client:
        body = {"workspace_id": 3, "task": "Check the existing module", "screenshot_paths": ["/models"]}
        refused = await client.post("/sessions", json={**body, "deploy_to_dev": True})
        assert refused.status_code == 400
        assert "no longer deploy" in refused.json()["detail"]
        workspace.assert_not_awaited()
        create.assert_not_awaited()
        for legacy in ({}, {"deploy_to_dev": False}):
            response = await client.post("/sessions", json={**body, **legacy})
            assert response.status_code == 202
            assert create.call_args.kwargs["deploy_to_dev"] is False
            assert create.call_args.kwargs["screenshot_paths"] == ["/models"]


async def test_session_messages_require_operator_and_read_only_the_selected_artifact(monkeypatch, tmp_path):
    import json
    from unittest.mock import AsyncMock

    import httpx
    from app.auth import require_agent_operator

    monkeypatch.setattr(main, "artifact_dir", lambda sid: tmp_path / str(sid))
    monkeypatch.setattr(main.db, "get_session", AsyncMock(side_effect=lambda sid: {"id": sid} if sid == 7 else None))
    directory = tmp_path / "7"
    directory.mkdir()
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=main.app), base_url="http://test") as client:
        assert (await client.get("/sessions/7/messages")).status_code == 401
        monkeypatch.setitem(main.app.dependency_overrides, require_agent_operator, lambda: None)
        assert (await client.get("/sessions/8/messages")).status_code == 404
        assert (await client.get("/sessions/7/messages")).json() == {"messages": [], "omitted": 0}
        path = directory / "messages.json"
        row = {"id": "a" * 32, "actor": "main", "text": "Two\nparagraphs", "truncated": False}
        path.write_text(json.dumps({"messages": [{**row, "internal": "ignored"}], "omitted": 0}))
        first = await client.get("/sessions/7/messages")
        assert first.json() == {"messages": [row], "omitted": 0}
        assert (
            await client.get("/sessions/7/messages", headers={"If-None-Match": first.headers["etag"]})
        ).status_code == 304
        path.write_text("x" * (512 * 1024 + 1))
        assert (await client.get("/sessions/7/messages")).status_code == 503
        path.unlink()
        path.symlink_to(tmp_path / "outside")
        assert (await client.get("/sessions/7/messages")).status_code == 503


@pytest.mark.parametrize("value", [0, 511, 1_048_577, 6144.5, "6144", True])
def test_rejects_invalid_manual_memory_values(value):
    from app.schemas import SessionCreate
    from pydantic import ValidationError

    with pytest.raises(ValidationError, match="memory_override_mb"):
        SessionCreate(workspace_id=3, task="Fix the flaky test", memory_override_mb=value)


@pytest.mark.parametrize(("budget", "status_code"), [(None, 409), (4096, 422)])
async def test_cannot_queue_manual_memory_without_a_sufficient_budget(monkeypatch, budget, status_code):
    from app import memory_budget
    from app.schemas import SessionCreate

    monkeypatch.setattr(
        memory_budget, "current", lambda: None if budget is None else memory_budget.Budget(budget, 8192, "test")
    )
    with pytest.raises(HTTPException) as exc:
        await main.create_session(
            SessionCreate(workspace_id=3, task="Fix the flaky test", memory_override_mb=6144),
            principal=_principal(),
        )
    assert exc.value.status_code == status_code
