"""The rolling deployment of a core: what runs next to what, what is held, and what comes back on a failure."""

from __future__ import annotations

import json
from dataclasses import dataclass
from itertools import count
from pathlib import Path

import pytest
from conftest import queued

from logos_node_manager.config import Settings
from logos_node_manager.core_target import CoreTarget
from logos_node_manager.deployer import Deployer
from logos_node_manager.docker_ops import ROLLING_LABEL, ContainerInfo, ImageInfo, ProjectContainer, ServiceDefinition
from logos_node_manager.rolling import RETIRE_FILE
from logos_node_manager.runner import CommandResult
from logos_node_manager.state import Outcome, Phase, StateStore

SERVICES = [
    "traefik-discovery",
    "traefik",
    "logos-rate-gateway",
    "logos-db",
    "logos-webservice",
    "logos-gateway",
    "logos-orchestrator",
]
THIRD_PARTY = {"traefik-discovery": "registry.example/sockguard:3.3.0", "traefik": "traefik:v3.8.0"}
WITH_HEALTH_CHECK = {"logos-rate-gateway", "logos-db", "logos-gateway", "logos-orchestrator"}
CAN_RUN_TWICE = {"logos-rate-gateway", "logos-gateway"}
TRAEFIK_LABELS = {"traefik.http.services.logos-gateway-svc.loadbalancer.server.port": "8081"}
CONTROL = "http://127.0.0.1:8081/internal/deploy/"


@dataclass
class Copy:
    id: str
    service: str
    tag: str
    running: bool = True
    health: str | None = None
    restarts: int = 0
    restarting: bool = False
    hung: bool = False
    retired: bool = False
    flagged: bool = False


class Project:
    """The compose project of a core host, with copies that answer like the gateway and nginx containers do."""

    def __init__(self) -> None:
        self.ids = count(1)
        self.copies = [self._start(service, "v1") for service in SERVICES]
        # The services whose image is another one with v2.
        self.changed = {"logos-rate-gateway", "logos-db", "logos-gateway"}
        self.new_labels = dict(TRAEFIK_LABELS)
        self.gateway_replicas = 1
        # Services whose copies of v2 fail their health check.
        self.broken: set[str] = set()
        # Services whose copies of v2 crash over and over.
        self.crashing: set[str] = set()
        # Services whose copies of v2 run and answer nothing.
        self.hanging: set[str] = set()
        # Services whose copies Compose removes for v2 and then fails to make.
        self.lost: set[str] = set()
        # Whether the gateways of v2 cannot use the database, while their health check passes.
        self.new_gateway_cannot_read = False
        self.control_answers = True
        self.hold_answers = True
        # How many status questions a copy answers with a request that still runs.
        self.busy: dict[str, int] = {}
        self.log: list[tuple] = []

    def _start(self, service: str, tag: str) -> Copy:
        copy = Copy(f"{service}-{next(self.ids)}", service, tag)
        copy.health = "healthy" if service in WITH_HEALTH_CHECK else None
        if service in getattr(self, "broken", set()) and tag == "v2":
            copy.health = "unhealthy"
        if service in getattr(self, "crashing", set()) and tag == "v2":
            copy.health, copy.restarting, copy.restarts = "starting", True, 3
        if service in getattr(self, "hanging", set()) and tag == "v2":
            copy.health, copy.hung = "unhealthy", True
        return copy

    def of(self, service: str) -> list[Copy]:
        return [copy for copy in self.copies if copy.service == service]

    def _copy(self, container_id: str) -> Copy | None:
        return next((copy for copy in self.copies if copy.id == container_id), None)

    @staticmethod
    def _ref(service: str, tag: str) -> str:
        return THIRD_PARTY.get(service, f"registry.example/logos/{service}:{tag}")

    def _info(self, copy: Copy) -> ContainerInfo:
        labels = dict(TRAEFIK_LABELS) if copy.service == "logos-gateway" else {}
        if copy.service in CAN_RUN_TWICE:
            labels[ROLLING_LABEL] = "1"
        return ContainerInfo(
            id=copy.id,
            image_id=f"sha256:{copy.service}:{copy.tag}",
            image_ref=self._ref(copy.service, copy.tag),
            status="running" if copy.running else "exited",
            running=copy.running,
            restarting=copy.restarting,
            exit_code=0,
            restart_count=copy.restarts,
            health="unhealthy" if copy.retired or copy.flagged else copy.health,
            config_hash=f"{copy.service}-config",
            labels=tuple(sorted(labels.items())),
        )

    # ------------------------------------------------------------------ the ProjectDocker interface

    def project_containers(self) -> list[ProjectContainer]:
        return [ProjectContainer(copy.service, self._info(copy)) for copy in self.copies]

    def services(self) -> list[str]:
        return list(SERVICES)

    def replicas(self, service: str | None = None) -> int:
        return self.gateway_replicas if service == "logos-gateway" else 1

    def service_definitions(self, tag: str) -> dict[str, ServiceDefinition]:
        return {
            service: ServiceDefinition(
                image=self._ref(service, tag),
                container_name="",
                labels=dict(self.new_labels) if service == "logos-gateway" else {},
            )
            for service in SERVICES
        }

    def service_hash(self, service: str, tag: str) -> str:
        return f"{service}-config"

    def inspect_image(self, reference: str) -> ImageInfo:
        name, _, tag = reference.removeprefix("sha256:").rpartition(":")
        service = next((s for s in SERVICES if name.endswith(s) or THIRD_PARTY.get(s) == reference), name)
        content = "new" if tag == "v2" and service in self.changed else "old"
        labels = frozenset({ROLLING_LABEL}) if service in CAN_RUN_TWICE else frozenset()
        return ImageInfo(runs=f"{service}:{content}", labels=labels)

    def up_services(self, tag, services, *, scale=None, deps=True, recreate=True, remove_orphans=False):
        self.log.append(("up", tuple(services), tag, recreate))
        for service in services:
            if tag == "v2" and service in self.lost:
                self.copies = [copy for copy in self.copies if copy.service != service]
                return CommandResult(("up",), 1, stderr="cannot create the container")
            existing = self.of(service)
            wanted = (scale or {}).get(service, 1)
            if recreate:
                if len(existing) == wanted and all(
                    copy.running and self._ref(service, copy.tag) == self._ref(service, tag) for copy in existing
                ):
                    continue
                self.copies = [copy for copy in self.copies if copy.service != service]
                existing = []
            for copy in existing:
                copy.running = True
            self.copies += [self._start(service, tag) for _ in range(wanted - len(existing))]
        return CommandResult(("up",), 0)

    def exec_in(self, container_id: str, *command: str) -> CommandResult:
        copy = self._copy(container_id)
        if copy is None or not copy.running or copy.restarting or copy.hung:
            return CommandResult(command, 1, stderr="container is not running")
        if command[0] == "touch":
            copy.flagged = True
            self.log.append(("touch", copy.id))
        elif command[0] == "rm":
            copy.flagged = False
        elif command[-1].startswith(CONTROL):
            return self._control(copy, command[-1].removeprefix(CONTROL).partition("?")[0])
        else:
            answered = any(g.running and not g.retired for g in self.of("logos-gateway"))
            return CommandResult(command, 1, stderr=f"  HTTP/1.1 {401 if answered else 502} x")
        return CommandResult(command, 0)

    def _control(self, copy: Copy, action: str) -> CommandResult:
        database_up = any(d.running and d.health == "healthy" for d in self.of("logos-db"))
        refused = (
            copy.service != "logos-gateway"
            or not self.control_answers
            or (action == "hold" and not self.hold_answers)
            or (action in ("ready", "release") and not database_up)
            or (action == "ready" and copy.tag == "v2" and self.new_gateway_cannot_read)
        )
        if refused:
            return CommandResult(("wget",), 1, stderr="server returned error")
        if action != "status":
            self.log.append((action, copy.id))
        if action == "retire":
            copy.retired = True
        elif action == "resume":
            copy.retired = False
        waiting = 0
        if action == "status" and self.busy.get(copy.id, 0) > 0:
            self.busy[copy.id] -= 1
            waiting = 1
            self.log.append(("busy", copy.id))
        answer = {"waiting": waiting, "jobs": 0, "batches": 0, "retired": copy.retired}
        return CommandResult(("wget",), 0, stdout=json.dumps(answer))

    def start_container(self, container_id: str) -> CommandResult:
        self._copy(container_id).running = True
        return CommandResult(("start",), 0)

    def stop_container(self, container_id: str, grace_s: int | None = None) -> CommandResult:
        self.log.append(("stop", container_id))
        copy = self._copy(container_id)
        if copy:
            copy.running = False
        return CommandResult(("stop",), 0)

    def remove_container(self, container_id: str) -> CommandResult:
        self.log.append(("remove", container_id))
        self.copies = [copy for copy in self.copies if copy.id != container_id]
        return CommandResult(("rm",), 0)

    def up_project(self, tag: str, replicas: int) -> CommandResult:
        self.log.append(("up_project", tag))
        self.copies = [self._start(service, tag) for service in SERVICES]
        return CommandResult(("up",), 0)

    def pull_project(self, tag: str) -> CommandResult:
        return CommandResult(("pull",), 0)

    def missing_bind_sources(self, tag: str) -> list[str]:
        return []

    def keep_for_rollback(self, containers: list[ProjectContainer]) -> str:
        return "v1"

    def rollback_tag(self, previous_tag: str) -> str:
        return previous_tag

    def use_compose(self, path) -> None:
        pass

    def service_logs(self, services: list[str], lines: int = 30) -> str:
        self.log.append(("service_logs", tuple(services)))
        return "service log line"

    def prune_images(self) -> CommandResult:
        return CommandResult(("prune",), 0)

    # ------------------------------------------------------------------ for the tests

    def at(self, *entry) -> int:
        """Where in the log the first entry that begins like this is."""
        return next(i for i, logged in enumerate(self.log) if logged[: len(entry)] == entry)

    def ups(self) -> list[tuple]:
        return [logged for logged in self.log if logged[0] == "up"]


@pytest.fixture
def project() -> Project:
    return Project()


@pytest.fixture
def rolling_settings(tmp_path) -> Settings:
    (tmp_path / "project").mkdir()
    return Settings.from_env(
        {
            "NODE_MANAGER_KIND": "core",
            "NODE_MANAGER_PROJECT_DIR": str(tmp_path / "project"),
            "NODE_MANAGER_STATE_DIR": str(tmp_path / "state"),
            "NODE_MANAGER_STABILITY_WINDOW_S": "10",
            "NODE_MANAGER_POLL_INTERVAL_S": "5",
            "NODE_MANAGER_CORE_VERIFY_TIMEOUT_S": "60",
            "NODE_MANAGER_ROLLING_ENABLED": "true",
            "NODE_MANAGER_CORE_DRAIN_TIMEOUT_S": "60",
        }
    )


@pytest.fixture
def deployer(rolling_settings, project, clock) -> Deployer:
    return Deployer(
        rolling_settings,
        None,
        StateStore(rolling_settings.state_dir),
        target_factory=lambda d: CoreTarget(d, project, probe=lambda url: True),
        clock=clock,
        sleep=clock.sleep,
        now=lambda: "2026-01-01T00:00:00.000000+00:00",
    )


def deploy(deployer: Deployer):
    return deployer.process(queued(deployer.store, "v2"))


def notes(record) -> str:
    return "\n".join(event["note"] for event in record.events)


def test_new_copies_take_over_before_the_old_ones_stop(deployer, project):
    old_gateway, old_nginx = project.of("logos-gateway")[0].id, project.of("logos-rate-gateway")[0].id

    record = deploy(deployer)

    assert record.outcome is Outcome.SUCCEEDED and record.rolling and record.verified_at
    assert set(record.rolling_services) == {"logos-rate-gateway", "logos-db", "logos-gateway"}
    # Compose never replaces a gateway copy: it only starts new ones next to the old ones.
    assert not [up for up in project.ups() if up[3] and {"logos-gateway", "logos-rate-gateway"} & set(up[1])]
    database_up = project.at("up", ("logos-db",))
    assert project.at("hold", old_gateway) < database_up < project.at("release", old_gateway)
    new_gateway = project.of("logos-gateway")[0].id
    assert new_gateway != old_gateway
    assert project.at("ready", new_gateway) < project.at("retire", old_gateway) < project.at("stop", old_gateway)
    # The rate gateway goes last: requests to the old gateway pass through it.
    assert project.at("touch", old_nginx) < database_up
    assert project.at("remove", old_gateway) < project.at("stop", old_nginx)
    assert [len(project.of(s)) for s in ("logos-gateway", "logos-rate-gateway")] == [1, 1]


def test_the_old_gateway_is_removed_only_after_its_requests_ended(deployer, project):
    old = project.of("logos-gateway")[0].id
    project.busy[old] = 3

    record = deploy(deployer)

    assert record.outcome is Outcome.SUCCEEDED
    assert [entry for entry in project.log if entry == ("busy", old)] == [("busy", old)] * 3
    assert project.at("remove", old) > max(i for i, entry in enumerate(project.log) if entry == ("busy", old))
    assert "waiting for the gateway that leaves: 1 request(s)" in notes(record)


def test_requests_that_outlast_the_limit_are_cut_and_noted(deployer, project):
    old = project.of("logos-gateway")[0].id
    project.busy[old] = 10**6

    record = deploy(deployer)

    assert record.outcome is Outcome.SUCCEEDED
    assert "still busy after 60 s, cutting: 1 request(s)" in notes(record)
    assert project.at("remove", old)


def test_services_that_did_not_change_are_left_alone(deployer, project):
    project.changed = {"logos-gateway"}
    database, nginx = project.of("logos-db")[0].id, project.of("logos-rate-gateway")[0].id

    record = deploy(deployer)

    assert record.outcome is Outcome.SUCCEEDED and record.rolling_services == ["logos-gateway"]
    assert [copy.id for copy in project.of("logos-db") + project.of("logos-rate-gateway")] == [database, nginx]
    assert not [entry for entry in project.log if entry[0] in ("hold", "touch")]


@pytest.mark.parametrize(
    ("prepare", "reason"),
    [
        # The first deployment that brings the rolling replacement: the gateway that runs cannot leave service.
        (lambda project: setattr(project, "control_answers", False), "cannot be taken out of service"),
        # Traefik drops a service that two copies define differently, so they must not run next to each other.
        (lambda project: project.new_labels.update({next(iter(TRAEFIK_LABELS)): "9000"}), "Traefik label"),
    ],
)
def test_a_host_that_cannot_run_two_copies_replaces_everything_at_once(deployer, project, prepare, reason):
    prepare(project)

    record = deploy(deployer)

    assert record.outcome is Outcome.SUCCEEDED and record.rolling is False
    assert ("up_project", "v2") in project.log and not project.ups()
    assert reason in notes(record)


def test_the_database_is_not_replaced_when_requests_cannot_be_held(deployer, project):
    project.hold_answers = False
    database, nginx = project.of("logos-db")[0].id, project.of("logos-rate-gateway")[0].id

    record = deploy(deployer)

    assert record.outcome is Outcome.ROLLED_BACK
    assert "a gateway does not hold requests" in record.message
    assert [copy.id for copy in project.of("logos-db")] == [database]
    # The old rate gateway is back in the pool, and the new one is gone.
    assert [copy.id for copy in project.of("logos-rate-gateway")] == [nginx]
    assert project.of("logos-rate-gateway")[0].flagged is False
    assert not [up for up in project.ups() if "logos-webservice" in up[1]]


def test_a_new_gateway_that_fails_leaves_the_old_one_serving(deployer, project):
    project.broken = {"logos-gateway"}
    old = project.of("logos-gateway")[0].id

    record = deploy(deployer)

    assert record.outcome is Outcome.ROLLED_BACK
    assert "logos-gateway as unhealthy" in record.message
    assert record.failure_logs == "service log line"
    assert [copy.id for copy in project.of("logos-gateway")] == [old]
    assert ("retire", old) not in project.log
    # The database had been replaced, so it goes back under a hold as well.
    held = [i for i, entry in enumerate(project.log) if entry == ("hold", old)]
    back = project.at("up", ("logos-db",), "v1")
    assert held[-1] < back < max(i for i, entry in enumerate(project.log) if entry == ("release", old))
    assert {copy.tag for copy in project.of("logos-webservice")} == {"v1"}


@pytest.mark.parametrize(
    "fault",
    [
        lambda project: setattr(project, "new_gateway_cannot_read", True),
        lambda project: project.crashing.add("logos-gateway"),
        lambda project: project.hanging.add("logos-gateway"),
    ],
    ids=["cannot read the database", "crashes", "hangs"],
)
def test_a_new_gateway_that_is_no_use_does_not_hold_up_the_rollback(deployer, project, fault):
    fault(project)
    old = project.of("logos-gateway")[0].id

    record = deploy(deployer)

    assert record.outcome is Outcome.ROLLED_BACK
    assert [copy.id for copy in project.of("logos-gateway")] == [old]
    assert "still busy" not in notes(record) and "do not answer" not in notes(record)
    if project.crashing:
        # A copy that restarts over and over is not asked to leave service.
        assert "does not leave service" not in notes(record)


@pytest.mark.parametrize("service", ["logos-db", "logos-webservice"])
def test_a_rollback_makes_again_what_compose_removed_and_did_not_replace(deployer, project, service):
    project.lost = {service}

    record = deploy(deployer)

    assert record.outcome is Outcome.ROLLED_BACK
    assert [copy.tag for copy in project.of(service)] == ["v1"]


def test_a_rollback_brings_the_old_gateway_back_before_the_new_one_leaves(deployer, project):
    project.broken = {"logos-orchestrator"}
    old = project.of("logos-gateway")[0].id

    record = deploy(deployer)

    assert record.outcome is Outcome.ROLLED_BACK
    new = next(entry[1] for entry in project.log if entry[0] == "ready" and entry[1] != old)
    assert project.at("retire", old) < project.at("resume", old) < project.at("retire", new)
    assert [copy.id for copy in project.of("logos-gateway")] == [old]
    assert project.of("logos-gateway")[0].retired is False


def test_there_is_no_rollback_once_the_new_version_passed_its_checks(deployer, project):
    record = queued(deployer.store, "v2")
    record.phase, record.rolling, record.verified_at = Phase.VERIFYING, True, "2026-01-01T00:00:00+00:00"
    record.rollback_images_kept = True

    deployer.give_up(record, RuntimeError("boom"))

    assert record.outcome is Outcome.SUCCEEDED and "old copies may be left" in record.message
    assert not project.ups()


def test_after_a_restart_only_the_old_copies_are_left_to_end(deployer, project):
    old = project.of("logos-gateway")[0]
    old.retired = True
    project.copies.append(project._start("logos-gateway", "v2"))
    record = queued(deployer.store, "v2")
    record.previous_container_ids = [copy.id for copy in project.copies[:-1]]
    record.phase, record.rolling, record.verified_at = Phase.VERIFYING, True, "2026-01-01T00:00:00+00:00"
    # A new copy that fails now does not take the deployment back: it passed its checks before.
    project.copies[-1].restarts = 1
    deployer.store.save(record)

    ended = deployer.process(record)

    assert ended.outcome is Outcome.SUCCEEDED
    assert old.id not in [copy.id for copy in project.copies]


def test_nginx_reports_unhealthy_for_the_file_that_the_deployer_creates():
    # The path stands in two files. If they differ, the old copy keeps getting requests until it is removed.
    nginx = Path(__file__).parents[2] / "rate-limit-gateway" / "nginx.conf"
    assert f"if (-f {RETIRE_FILE}) {{" in nginx.read_text()
