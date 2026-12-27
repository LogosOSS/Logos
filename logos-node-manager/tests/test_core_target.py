"""The core target: pull, check the host, replace the services, check them, and roll back when they do not run."""

from __future__ import annotations

from dataclasses import replace
from itertools import count
from pathlib import Path

import pytest
from conftest import FakeEngine, queued

from logos_node_manager.compose_source import ComposeSource
from logos_node_manager.config import Settings
from logos_node_manager.core_target import NO_ROLLBACK, CoreTarget
from logos_node_manager.deployer import Deployer
from logos_node_manager.docker_ops import ROLLBACK_TAG, ContainerInfo, ProjectContainer
from logos_node_manager.errors import DockerError, Interrupted
from logos_node_manager.runner import CommandResult
from logos_node_manager.state import FailureKind, Outcome, Phase, StateStore

SERVICES = ["logos-orchestrator", "logos-webservice", "logos-db"]


def container(cid: str, *, health: str | None = None, **fields) -> ContainerInfo:
    values = {
        "id": cid,
        "image_id": f"sha256:{cid}",
        "image_ref": "registry/logos/x:latest",
        "status": "running",
        "running": True,
        "restarting": False,
        "exit_code": 0,
        "restart_count": 0,
        "health": health,
    }
    values.update(fields)
    return ContainerInfo(**values)


class FakeProject:
    """The compose project as the core target sees it. Every field is a knob a test can turn."""

    def __init__(self) -> None:
        self.ids = count(1)
        self.containers = [
            ProjectContainer("logos-orchestrator", container("old-orch")),
            ProjectContainer("logos-webservice", container("old-web")),
            ProjectContainer("logos-db", container("old-db", health="healthy", restart_count=3)),
        ]
        self.service_names = list(SERVICES)
        self.replica_count = 1
        self.gateway_count = 1
        self.pull_error: str | None = None
        self.up_error: str | None = None
        # What ``up`` does to the containers. None: replace the two Logos services. A function can do anything else.
        self.on_up = self.replace_logos_services
        # Containers handed out one per call of project_containers, then the last one stays.
        self.timeline: list[list[ProjectContainer]] = []
        self.calls: list[tuple] = []
        self.logs = "service log line"
        self.prune_error = False
        self.pull_image_error = False
        # The containers that ran before the deployment. The rollback starts fresh copies of them.
        self.before = list(self.containers)
        self.ran_tag: str | None = "v1"
        self.keep_error: str | None = None
        self.missing_binds: list[str] = []
        self.bind_check_error: str | None = None
        self.rollback_up_error: str | None = None
        self.on_rollback = self.restore_previous_services
        # The tag the rollback starts the kept images under: the tag that ran, while it still names them.
        self.rollback_with = ROLLBACK_TAG

    def restore_previous_services(self) -> None:
        self.containers = [
            ProjectContainer(old.service, container(f"rb-{old.info.id}", health=old.info.health)) for old in self.before
        ]

    def replace_logos_services(self) -> None:
        self.containers = [
            ProjectContainer("logos-orchestrator", container(f"new-orch-{next(self.ids)}")),
            ProjectContainer("logos-webservice", container(f"new-web-{next(self.ids)}")),
            self.containers[2],
        ]

    # ------------------------------------------------------------------ the ProjectDocker interface

    def pull_project(self, tag: str) -> CommandResult:
        self.calls.append(("pull_project", tag))
        if self.pull_error:
            return CommandResult(("pull",), 1, stderr=self.pull_error)
        return CommandResult(("pull",), 0)

    def up_project(self, tag: str, replicas: int) -> CommandResult:
        self.calls.append(("up_project", tag, replicas))
        rollback = tag == self.rollback_with
        error = self.rollback_up_error if rollback else self.up_error
        if error:
            return CommandResult(("up",), 1, stderr=error)
        (self.on_rollback if rollback else self.on_up)()
        return CommandResult(("up",), 0)

    def replicas(self, service: str | None = None) -> int:
        if service in (None, "logos-webservice"):
            return self.replica_count
        return self.gateway_count if service == "logos-gateway" else 1

    def services(self) -> list[str]:
        return list(self.service_names)

    def project_containers(self) -> list[ProjectContainer]:
        if self.timeline:
            current = self.timeline[0]
            if len(self.timeline) > 1:
                self.timeline.pop(0)
            return current
        return list(self.containers)

    def service_logs(self, services: list[str], lines: int = 30) -> str:
        self.calls.append(("service_logs", tuple(services)))
        return self.logs

    def prune_images(self) -> CommandResult:
        self.calls.append(("prune_images",))
        return CommandResult(("prune",), 1 if self.prune_error else 0, stderr="denied" if self.prune_error else "")

    def pull_image(self, reference: str) -> CommandResult:
        self.calls.append(("pull_image", reference))
        return CommandResult(("pull",), 1 if self.pull_image_error else 0, stderr="denied")

    def use_compose(self, path) -> None:
        self.calls.append(("use_compose", path))

    def validate(self, tag: str) -> CommandResult:
        self.calls.append(("validate", tag))
        return CommandResult(("config",), 0)

    def rollback_tag(self, previous_tag: str) -> str:
        self.calls.append(("rollback_tag", previous_tag))
        return self.rollback_with

    def keep_for_rollback(self, containers: list[ProjectContainer]) -> str | None:
        self.calls.append(("keep_for_rollback", tuple(c.info.id for c in containers)))
        if self.keep_error:
            raise DockerError(self.keep_error)
        return self.ran_tag

    def missing_bind_sources(self, tag: str) -> list[str]:
        self.calls.append(("missing_bind_sources", tag))
        if self.bind_check_error:
            raise DockerError(self.bind_check_error)
        return list(self.missing_binds)


def names(project: FakeProject) -> list[str]:
    """The calls that change or read the project, without the ones that only choose the compose file."""
    return [call[0] for call in project.calls if call[0] not in ("use_compose", "validate")]


@pytest.fixture
def core_settings(tmp_path) -> Settings:
    (tmp_path / "project").mkdir()
    return Settings.from_env(
        {
            "NODE_MANAGER_KIND": "core",
            "NODE_MANAGER_PROJECT_DIR": str(tmp_path / "project"),
            "NODE_MANAGER_STATE_DIR": str(tmp_path / "state"),
            "NODE_MANAGER_STABILITY_WINDOW_S": "10",
            "NODE_MANAGER_POLL_INTERVAL_S": "5",
            "NODE_MANAGER_CORE_VERIFY_TIMEOUT_S": "60",
        }
    )


@pytest.fixture
def project() -> FakeProject:
    return FakeProject()


@pytest.fixture
def probe_answers() -> dict:
    return {"ok": True, "urls": []}


@pytest.fixture
def make_core(core_settings, project, clock, probe_answers):
    def build(settings: Settings | None = None, **overrides) -> tuple[Deployer, StateStore]:
        settings = settings or core_settings
        store = StateStore(settings.state_dir)

        def probe(url: str) -> bool:
            probe_answers["urls"].append(url)
            return probe_answers["ok"]

        deployer = Deployer(
            settings,
            None,
            store,
            target_factory=lambda d: CoreTarget(d, project, probe=probe),
            clock=clock,
            sleep=clock.sleep,
            now=lambda: "2026-01-01T00:00:00.000000+00:00",
            **overrides,
        )
        return deployer, store

    return build


def run(make_core, tag: str = "v2", settings: Settings | None = None):
    deployer, store = make_core(settings)
    record = deployer.process(queued(store, tag))
    return record


def test_a_good_deployment_replaces_checks_and_cleans_up(make_core, project):
    record = run(make_core)

    assert record.outcome is Outcome.SUCCEEDED
    assert record.phase is Phase.DONE
    assert record.message == "now running tag v2"
    assert names(project) == [
        "keep_for_rollback",
        "pull_project",
        "missing_bind_sources",
        "up_project",
        "prune_images",
    ]
    assert ("up_project", "v2", 1) in project.calls
    assert record.rollback_images_kept and record.previous_tag == "v1"


@pytest.fixture
def make_tagged_core(core_settings, project, clock):
    """A core host that takes its compose file from the image of the tag."""

    def build() -> tuple[Deployer, StateStore, ComposeSource]:
        core_settings.env_file.parent.mkdir(parents=True, exist_ok=True)
        core_settings.env_file.write_text(
            "REGISTRY=registry.example/logos\nNODE_MANAGER_COMPOSE_FROM_TAG=true\n", encoding="utf-8"
        )
        store = StateStore(core_settings.state_dir)
        source = ComposeSource(core_settings, FakeEngine(), store.compose_dir)
        deployer = Deployer(
            core_settings,
            project,
            store,
            target_factory=lambda d: CoreTarget(d, project, probe=lambda url: True),
            clock=clock,
            sleep=clock.sleep,
            now=lambda: "2026-01-01T00:00:00.000000+00:00",
            compose=source,
        )
        return deployer, store, source

    return build


def test_a_core_host_takes_the_file_of_the_core_from_the_tag_and_notes_it_for_the_next_rollback(
    make_tagged_core, project
):
    deployer, store, source = make_tagged_core()

    first = deployer.process(queued(store, "v2"))

    assert first.outcome is Outcome.SUCCEEDED
    assert Path(first.compose_file).name == "core.yaml"
    assert ("use_compose", Path(first.compose_file)) in project.calls and ("validate", "v2") in project.calls
    assert source.current_path() is not None

    second = deployer.process(queued(store, "v3", deployment_id="run-2"))

    assert second.outcome is Outcome.SUCCEEDED
    assert second.previous_compose_file == str(source.current_path())
    assert second.rollback_images_kept


def test_a_core_host_rolls_back_with_the_compose_file_that_ran_before(make_tagged_core, project):
    deployer, store, source = make_tagged_core()
    deployer.process(queued(store, "v2"))
    ran_before = source.current_path()
    project.before = list(project.containers)
    project.up_error = "port is already allocated"

    record = deployer.process(queued(store, "v3", deployment_id="run-2"))

    assert record.outcome is Outcome.ROLLED_BACK
    assert project.calls[-3:] == [
        ("use_compose", ran_before),
        ("rollback_tag", "v1"),
        ("up_project", ROLLBACK_TAG, 1),
    ]


def test_a_first_deployment_from_the_tag_cannot_roll_back(make_tagged_core, project):
    # No deployment ended well before, so it is unknown which compose file the running services came from.
    deployer, store, _ = make_tagged_core()
    project.up_error = "port is already allocated"

    record = deployer.process(queued(store, "v2"))

    assert record.outcome is Outcome.FAILED
    assert record.failure is FailureKind.SWAP_FAILED
    assert NO_ROLLBACK in record.message
    assert any("the compose file that ran is unknown" in event["note"] for event in record.events)
    assert ("up_project", ROLLBACK_TAG, 1) not in project.calls


def test_a_good_deployment_on_record_names_the_compose_file_that_ran(make_tagged_core, project, tmp_path):
    # A manager that did not note the file yet, such as one that did not roll back the core before, finds it in the
    # last deployment that ended well.
    deployer, store, source = make_tagged_core()
    deployer.process(queued(store, "v2"))
    ran_before = tmp_path / "ran-before.yaml"
    ran_before.write_text("services: {}\n", encoding="utf-8")
    good = store.load("run-1")
    good.compose_file = str(ran_before)
    store.save(good)
    source.remember(replace(good, compose_file=""))
    project.up_error = "boom"

    record = deployer.process(queued(store, "v3", deployment_id="run-2"))

    assert record.previous_compose_file == str(ran_before)
    assert record.outcome is Outcome.ROLLED_BACK


def test_the_record_notes_the_containers_that_ran_before(make_core):
    record = run(make_core)

    assert record.previous_container_ids == ["old-orch", "old-web", "old-db"]
    assert record.events[0]["note"] == "3 of 3 container(s) run now; deploying tag v2"


def test_core_deployment_waits_for_every_inference_gateway(make_core, project):
    project.gateway_count = 2
    project.service_names.append("logos-gateway")
    project.containers += [
        ProjectContainer("logos-gateway", container("old-gateway-1")),
        ProjectContainer("logos-gateway", container("old-gateway-2")),
    ]
    project.before = list(project.containers)

    def one_gateway() -> None:
        project.replace_logos_services()
        project.containers = project.containers[:3] + [ProjectContainer("logos-gateway", container("only-gateway"))]

    project.on_up = one_gateway

    record = run(make_core)

    assert record.outcome is Outcome.ROLLED_BACK
    assert "logos-gateway runs 1 of 2 ready copies" in record.message


def test_the_replica_count_is_passed_to_the_scaled_service(make_core, project):
    project.replica_count = 2
    project.on_up = lambda: setattr(
        project,
        "containers",
        [
            ProjectContainer("logos-orchestrator", container("new-orch")),
            ProjectContainer("logos-webservice", container("new-web-1")),
            ProjectContainer("logos-webservice", container("new-web-2")),
            ProjectContainer("logos-db", container("old-db", health="healthy")),
        ],
    )

    record = run(make_core)

    assert record.outcome is Outcome.SUCCEEDED
    assert ("up_project", "v2", 2) in project.calls


def test_a_failed_pull_leaves_the_services_alone(make_core, project):
    project.pull_error = "denied: unauthorized"

    record = run(make_core)

    assert record.outcome is Outcome.FAILED
    assert record.failure is FailureKind.PULL_FAILED
    assert "denied: unauthorized" in record.message
    assert "were not touched" in record.message
    assert names(project) == ["keep_for_rollback", "pull_project"]


def test_a_missing_bind_source_stops_the_deployment_before_anything_changes(make_core, project):
    project.missing_binds = ["logos-agent: /opt/logos/agent-worker-identities"]

    record = run(make_core)

    assert record.outcome is Outcome.FAILED
    assert record.failure is FailureKind.PULL_FAILED
    assert "tag v2 mounts paths that do not exist on this host: logos-agent: /opt/logos/agent-worker-identities" in (
        record.message
    )
    assert "were not touched" in record.message
    assert ("missing_bind_sources", "v2") in project.calls
    assert not [call for call in project.calls if call[0] == "up_project"]


def test_bind_sources_that_cannot_be_checked_stop_the_deployment(make_core, project):
    project.bind_check_error = "docker compose config failed: variable is not set"

    record = run(make_core)

    assert record.outcome is Outcome.FAILED
    assert record.failure is FailureKind.PULL_FAILED
    assert "could not be checked: docker compose config failed" in record.message
    assert not [call for call in project.calls if call[0] == "up_project"]


def test_a_failed_up_rolls_back_to_the_version_that_ran_before(make_core, project):
    project.up_error = "port is already allocated"

    record = run(make_core)

    assert record.outcome is Outcome.ROLLED_BACK
    assert record.failure is FailureKind.SWAP_FAILED
    assert record.message == "docker compose up failed: port is already allocated. Rolled back to tag v1."
    assert ("use_compose", None) in project.calls
    assert project.calls[-1] == ("up_project", ROLLBACK_TAG, 1)
    assert ("prune_images",) not in project.calls


def test_a_rollback_starts_the_tag_that_ran_while_it_still_names_the_kept_images(make_core, project):
    project.up_error = "boom"
    project.rollback_with = "v1"

    record = run(make_core)

    assert record.outcome is Outcome.ROLLED_BACK
    assert project.calls[-2:] == [("rollback_tag", "v1"), ("up_project", "v1", 1)]


def test_a_rollback_without_a_known_tag_names_the_version_that_ran_before(make_core, project):
    project.ran_tag = None
    project.up_error = "boom"

    record = run(make_core)

    assert record.outcome is Outcome.ROLLED_BACK
    assert record.message.endswith("Rolled back to the version that ran before.")


def test_images_that_cannot_be_kept_leave_no_rollback(make_core, project):
    project.keep_error = "no space left on device"
    project.up_error = "port is already allocated"

    record = run(make_core)

    assert record.outcome is Outcome.FAILED
    assert record.failure is FailureKind.SWAP_FAILED
    assert NO_ROLLBACK in record.message
    assert any("no space left on device" in event["note"] for event in record.events)
    assert ("up_project", ROLLBACK_TAG, 1) not in project.calls


def test_a_rollback_whose_up_fails_ends_as_a_failed_rollback(make_core, project):
    project.up_error = "port is already allocated"
    project.rollback_up_error = "no such image"

    record = run(make_core)

    assert record.outcome is Outcome.FAILED
    assert record.failure is FailureKind.ROLLBACK_FAILED
    assert record.message.startswith("docker compose up failed: port is already allocated. The rollback failed too:")
    assert "no such image" in record.message
    assert NO_ROLLBACK in record.message


def test_a_rollback_whose_services_do_not_come_up_ends_as_a_failed_rollback(make_core, project):
    project.up_error = "boom"
    project.on_rollback = lambda: setattr(project, "containers", project.before[2:])

    record = run(make_core)

    assert record.outcome is Outcome.FAILED
    assert record.failure is FailureKind.ROLLBACK_FAILED
    assert "The rollback failed too: not ready after 60 s" in record.message


def test_nothing_to_replace_ends_as_unchanged(make_core, project):
    project.on_up = lambda: None

    record = run(make_core)

    assert record.outcome is Outcome.UNCHANGED
    assert record.message == "every service already runs this version"
    assert ("prune_images",) not in project.calls


def test_nothing_to_replace_still_has_to_pass_the_checks(core_settings, make_core, project, probe_answers):
    # A failed deployment leaves its containers behind, so a repeat of it finds nothing to replace.
    settings = replace(core_settings, core_health_url="https://logos.example/api/info")
    project.on_up = lambda: None
    probe_answers["ok"] = False

    record = run(make_core, settings=settings)

    # The address does not answer for the version before either, so the rollback fails its check too.
    assert record.outcome is Outcome.FAILED
    assert record.failure is FailureKind.ROLLBACK_FAILED
    assert "does not answer yet" in record.message


def test_a_new_container_that_restarted_fails_the_deployment_with_its_log(make_core, project):
    def crash_loop() -> None:
        project.replace_logos_services()
        web = project.containers[1]
        project.containers[1] = ProjectContainer(web.service, container(web.info.id, restart_count=2))

    project.on_up = crash_loop

    record = run(make_core)

    assert record.outcome is Outcome.ROLLED_BACK
    assert record.failure is FailureKind.VERIFY_FAILED
    assert record.message.startswith("logos-webservice restarted 2 time(s)")
    assert record.message.endswith("Rolled back to tag v1.")
    assert record.failure_logs == "service log line"
    assert ("service_logs", ("logos-webservice",)) in project.calls
    assert ("prune_images",) not in project.calls


def test_an_old_container_with_old_restarts_is_no_problem(make_core, project):
    # The database container of the fixture ran before, with restart_count 3, and keeps running.
    record = run(make_core)

    assert record.outcome is Outcome.SUCCEEDED


def test_a_new_container_that_is_unhealthy_fails_the_deployment(make_core, project):
    def unhealthy() -> None:
        project.replace_logos_services()
        project.containers[0] = ProjectContainer("logos-orchestrator", container("new-orch", health="unhealthy"))

    project.on_up = unhealthy

    record = run(make_core)

    assert record.outcome is Outcome.ROLLED_BACK
    assert record.failure is FailureKind.VERIFY_FAILED
    assert record.message.startswith("the health check reports logos-orchestrator as unhealthy")


def test_an_old_container_that_is_unhealthy_for_a_moment_is_waited_for(make_core, project):
    def unhealthy_then_healthy() -> None:
        project.replace_logos_services()
        slow = [*project.containers[:2], ProjectContainer("logos-db", container("old-db", health="unhealthy"))]
        project.timeline = [slow, slow, list(project.containers)]

    project.on_up = unhealthy_then_healthy

    record = run(make_core)

    assert record.outcome is Outcome.SUCCEEDED
    assert any("logos-db runs 0 of 1 ready copy" in event["note"] for event in record.events)


def test_an_old_container_that_stays_unhealthy_fails_at_the_time_limit(make_core, project):
    def unhealthy() -> None:
        project.replace_logos_services()
        project.containers[2] = ProjectContainer("logos-db", container("old-db", health="unhealthy"))

    project.on_up = unhealthy

    record = run(make_core)

    assert record.failure is FailureKind.VERIFY_FAILED
    assert "not ready after" in record.message and "logos-db runs 0 of 1 ready copy" in record.message


def test_a_service_that_comes_up_late_is_waited_for(make_core, project, clock):
    project.replace_logos_services()
    complete = list(project.containers)
    without_web = [complete[0], complete[2]]
    project.on_up = lambda: None
    project.timeline = [without_web, without_web, complete]
    # ``begin`` and the check after ``up`` read the ids of the old containers: give them the old ones first.
    old = [
        ProjectContainer("logos-orchestrator", container("old-orch")),
        ProjectContainer("logos-webservice", container("old-web")),
        ProjectContainer("logos-db", complete[2].info),
    ]
    project.timeline = [old, without_web, without_web, without_web, complete]

    record = run(make_core)

    assert record.outcome is Outcome.SUCCEEDED
    assert clock.now > 0


def test_services_that_never_come_up_fail_after_the_time_limit(make_core, project):
    project.on_up = lambda: setattr(project, "containers", project.containers[:1] + project.containers[2:])

    record = run(make_core)

    assert record.outcome is Outcome.ROLLED_BACK
    assert record.failure is FailureKind.VERIFY_FAILED
    assert "not ready after 60 s" in record.message
    assert "logos-webservice runs 0 of 1 ready copy" in record.message


def test_the_address_of_logos_must_answer(core_settings, make_core, probe_answers):
    settings = replace(core_settings, core_health_url="https://logos.example/api/info")
    probe_answers["ok"] = False

    record = run(make_core, settings=settings)

    assert record.outcome is Outcome.FAILED
    assert record.failure is FailureKind.ROLLBACK_FAILED
    assert "https://logos.example/api/info does not answer yet" in record.message
    assert set(probe_answers["urls"]) == {"https://logos.example/api/info"}


def test_the_address_is_not_asked_when_none_is_set(make_core, probe_answers):
    record = run(make_core)

    assert record.outcome is Outcome.SUCCEEDED
    assert probe_answers["urls"] == []


def test_a_step_repeated_after_the_replacement_is_not_taken_for_unchanged(make_core, project):
    deployer, store = make_core()
    record = queued(store)
    # The manager stopped after ``up`` replaced the containers but before the record moved on.
    deployer.target.begin(record)
    project.replace_logos_services()
    record.phase = Phase.SWAPPING
    store.save(record)

    deployer.target.swap(record)

    assert record.phase is Phase.VERIFYING


def test_the_images_stay_after_a_failure(make_core, project):
    project.up_error = "boom"

    run(make_core)

    assert ("prune_images",) not in project.calls
    assert not [call for call in project.calls if call[0] == "pull_image"]


def test_a_legacy_core_runner_keeps_its_configured_workspace_image(make_core, project):
    reference = "registry.example/logos/logos-agent-workspace:v2"
    project.on_up = lambda: project.containers.append(
        ProjectContainer("logos-agent", container("legacy-runner", workspace_image=reference))
    )
    run(make_core)
    assert project.calls[-2:] == [("prune_images",), ("pull_image", reference)]


def test_a_dedicated_worker_environment_needs_no_core_workspace_pull(core_settings, make_core, project):
    core_settings.env_file.write_text("COMPOSE_PROFILES=agent\n", encoding="utf-8")
    project.on_up = lambda: project.containers.append(ProjectContainer("logos-agent", container("relay")))
    run(make_core)
    assert not [call for call in project.calls if call[0] == "pull_image"]


def test_a_failing_clean_up_never_changes_the_result(make_core, project):
    project.prune_error = True

    record = run(make_core)

    assert record.outcome is Outcome.SUCCEEDED


def test_the_deployment_stops_between_steps_when_asked(make_core):
    deployer, store = make_core(should_stop=lambda: True)

    with pytest.raises(Interrupted):
        deployer.process(queued(store))


def test_a_rollback_goes_on_after_a_restart(make_core, project):
    deployer, store = make_core()
    record = queued(store)
    deployer.target.begin(record)
    project.replace_logos_services()
    record.phase = Phase.ROLLING_BACK
    record.failure = FailureKind.VERIFY_FAILED
    record.message = "the check failed"
    store.save(record)

    deployer.process(store.load(record.id))

    record = store.load(record.id)
    assert record.outcome is Outcome.ROLLED_BACK
    assert record.message == "the check failed. Rolled back to tag v1."


def test_a_record_in_the_rollback_phase_without_kept_images_ends_as_failed(make_core):
    deployer, store = make_core()
    record = queued(store)
    record.phase = Phase.ROLLING_BACK
    record.message = "the check failed"

    deployer.target.roll_back(record)

    assert record.outcome is Outcome.FAILED
    assert record.failure is FailureKind.ROLLBACK_FAILED
    assert NO_ROLLBACK in record.message


def test_a_rollback_whose_compose_file_is_gone_ends_as_failed(make_core, tmp_path):
    deployer, store = make_core()
    record = queued(store)
    record.phase = Phase.ROLLING_BACK
    record.message = "the check failed"
    record.rollback_images_kept = True
    record.previous_compose_file = str(tmp_path / "gone.yaml")

    deployer.target.roll_back(record)

    assert record.outcome is Outcome.FAILED
    assert record.failure is FailureKind.ROLLBACK_FAILED
    assert "The compose file that ran before is gone" in record.message
