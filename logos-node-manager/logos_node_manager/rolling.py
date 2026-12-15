"""A deployment of Logos that lets cloud requests go on. Core host only, and off unless the host switches it on.

A plain deployment lets Compose replace every changed service at once: running requests are cut, and new ones fail
until the new version answers. A rolling deployment keeps serving cloud requests while it replaces them:

1. Traefik, when it changed. Its restart still cuts requests.
2. The rate gateway (nginx), when it changed: a new copy starts next to the old one, shows that a request through it
   reaches the inference gateway, and the old one is taken out of Traefik's pool.
3. The database, when it changed: the inference gateways hold new requests while it is replaced.
4. The webservice, which brings the database up to the new version.
5. The inference gateway, when it changed: new copies start next to the old ones, reach the database, and the old ones
   are taken out of service.
6. Every other service. Requests to local models are still cut when the orchestrator is replaced.

The old copies stay until the new version passed its checks, so that a rollback can bring them back without a gap. Then
they finish their requests, jobs and batches, and are removed.

Every step can be repeated after a restart of the manager: a copy that ran before the deployment is old, any other is
new, and what has been done is left as it is.
"""

from __future__ import annotations

import json
import logging
import re
from collections import Counter
from typing import TYPE_CHECKING, Callable

from logos_node_manager.docker_ops import (
    ROLLING_LABEL,
    ContainerInfo,
    ProjectContainer,
    ServiceDefinition,
    split_image_ref,
)
from logos_node_manager.state import Deployment, FailureKind, Outcome, Phase
from logos_node_manager.targets import Budget, start_failure

if TYPE_CHECKING:
    from logos_node_manager.core_target import CoreTarget

logger = logging.getLogger(__name__)

GATEWAY = "logos-gateway"
RATE_GATEWAY = "logos-rate-gateway"
DATABASE = "logos-db"
TRAEFIK = ("traefik-discovery", "traefik")
# The services that are replaced apart from the others: next to their old copies, or while requests are held.
_SEPARATE = (GATEWAY, RATE_GATEWAY, DATABASE)
# The file whose presence makes the rate gateway report itself unhealthy (see its nginx.conf). Its folder takes new
# files from root only, so the nginx workers, which handle the requests, cannot take their own gateway out of service.
RETIRE_FILE = "/run/logos-retire"
# The inference gateway answers these calls from inside its container only.
_GATEWAY_CONTROL = "http://127.0.0.1:8081/internal/deploy/"
# Only the inference gateway refuses an unknown key: any other service of the stack answers this request differently.
_REFUSED = re.compile(r"HTTP/[\d.]+ 401")
# How long a new rate gateway may take to reach the inference gateway, a running gateway to answer the deployer, and a
# copy to be reported unhealthy after it was told to leave.
_PROBE_TIMEOUT_S = 60.0
_CONTROL_TIMEOUT_S = 60.0
_TAKE_OUT_TIMEOUT_S = 120.0
# Traefik follows the health events of Docker with a short delay.
_SETTLE_S = 10.0
# The time the old rate gateway gets to end what still runs through it.
_RATE_GATEWAY_GRACE_S = 30

# What a wait asks: what is wrong, and what is still waited for. ``(None, None)`` ends the wait.
_Check = Callable[[], "tuple[str | None, str | None]"]


class Rolling:
    """The rolling replacement of one core host. ``CoreTarget`` asks it for the parts of the phases that differ."""

    def __init__(self, core: "CoreTarget") -> None:
        self.core = core

    @property
    def d(self):
        return self.core.d

    @property
    def docker(self):
        return self.core.docker

    # ------------------------------------------------------------------ Decision

    def plan(self, deployment: Deployment) -> tuple[list[str] | None, str]:
        """The changed services to replace the rolling way, or None and why the deployment replaces them plainly.

        Nothing that runs changes here.
        """
        if not self.d.settings.rolling_enabled:
            return None, ""
        if not deployment.rollback_images_kept:
            return None, "a rolling replacement needs a possible rollback"
        containers = self.docker.project_containers()
        gateways = [c.info for c in containers if c.service == GATEWAY and c.info.running]
        if not gateways:
            return None, "no inference gateway runs"
        if not all(self._answers(info.id) for info in gateways):
            return None, "the running inference gateway cannot be taken out of service"
        services = self.docker.services()
        definitions = self.docker.service_definitions(deployment.tag)
        changed = [
            service
            for service in (*TRAEFIK, *_SEPARATE)
            if service in services and self._changed(service, containers, definitions.get(service), deployment.tag)
        ]
        for service in (RATE_GATEWAY, GATEWAY):
            if service in changed:
                problem = self._cannot_run_two(service, containers, definitions.get(service))
                if problem:
                    return None, problem
        return changed, ""

    def _answers(self, container_id: str) -> bool:
        for attempt in range(3):
            if attempt:
                self.d.pause()
            if self._control(container_id, "status") is not None:
                return True
        return False

    def _changed(
        self, service: str, containers: list[ProjectContainer], definition: ServiceDefinition | None, tag: str
    ) -> bool:
        """Whether something else than what runs now would run after a ``compose up``. In doubt it counts as changed."""
        running = [c.info for c in containers if c.service == service and c.info.running]
        if definition is None or len(running) != self.docker.replicas(service):
            return True
        target = self.docker.inspect_image(definition.image)
        for info in running:
            ran_tag = split_image_ref(info.image_ref)[1]
            # With the tag that runs, the hash differs only when the configuration changed, not for a new tag alone.
            if (
                not ran_tag
                or info.config_hash is None
                or self.docker.service_hash(service, ran_tag) != info.config_hash
            ):
                return True
            current = self.docker.inspect_image(info.image_id)
            if target is None or current is None or current.runs != target.runs:
                return True
        return False

    def _cannot_run_two(
        self, service: str, containers: list[ProjectContainer], definition: ServiceDefinition | None
    ) -> str:
        """Why a new copy of the service cannot run next to the old ones, or an empty string."""
        if definition is None or definition.container_name:
            return f"the compose file does not allow two copies of {service}"
        running = [c.info for c in containers if c.service == service and c.info.running]
        image = self.docker.inspect_image(definition.image)
        if (
            image is None
            or ROLLING_LABEL not in image.labels
            or any(ROLLING_LABEL not in dict(i.labels) for i in running)
        ):
            return f"the old or the new image of {service} cannot run next to another copy"
        for info in running:
            for name, value in info.labels:
                # Traefik drops a router or a service that two copies define in different ways.
                if name.startswith("traefik.") and definition.labels.get(name, value) != value:
                    return f"the Traefik label {name} of {service} changes"
        return ""

    # ------------------------------------------------------------------ Swap

    def swap(self, deployment: Deployment) -> None:
        for step in (
            self._traefik,
            self._rate_gateway,
            self._database,
            self._webservice,
            self._gateway,
            self._other_services,
        ):
            self.d.check_stop()
            problem = step(deployment)
            if problem:
                deployment.failure_logs = self.core.capture_logs()
                self.core.fail_over(deployment, FailureKind.SWAP_FAILED, problem)
                return
        self.d.advance(deployment, Phase.VERIFYING, f"started the services for tag {deployment.tag}")

    def _traefik(self, deployment: Deployment) -> str | None:
        if not any(service in deployment.rolling_services for service in TRAEFIK):
            return None
        services = [service for service in TRAEFIK if service in self.docker.services()]
        self.d.event(deployment, "restarting Traefik: this cuts the requests that run")
        result = self.docker.up_services(deployment.tag, services, deps=False)
        if not result.ok:
            return self._failed(f"docker compose up failed: {result.tail()}", *services)
        return self._wait(
            deployment, lambda: self.core.check_services(deployment, services), self.d.settings.swap_timeout_s
        )

    def _rate_gateway(self, deployment: Deployment) -> str | None:
        if RATE_GATEWAY not in deployment.rolling_services:
            return None
        problem = self._start_copies(deployment, RATE_GATEWAY)
        if problem:
            return problem

        def passes_on() -> tuple[str | None, str | None]:
            _, new = self._copies(deployment, RATE_GATEWAY)
            if all(self._passes_on(info.id) for info in new if info.running):
                return None, None
            return None, "a request through the new rate gateway does not reach the inference gateway yet"

        problem = self._wait(deployment, passes_on, _PROBE_TIMEOUT_S)
        if problem:
            return self._failed(problem, RATE_GATEWAY)
        old, _ = self._copies(deployment, RATE_GATEWAY)
        self._take_out(deployment, RATE_GATEWAY, old)
        return None

    def _passes_on(self, container_id: str) -> bool:
        """Whether a request through the rate gateway in a container reaches the inference gateway."""
        result = self.docker.exec_in(
            container_id,
            *("wget", "-S", "-T", "10", "-O", "/dev/null"),
            *("--header", "Authorization: Bearer logos-deployment-check"),
            "http://127.0.0.1/v1/models",
        )
        return _REFUSED.search(result.stderr) is not None

    def _database(self, deployment: Deployment) -> str | None:
        if DATABASE not in deployment.rolling_services:
            return None
        return self._replace_database(deployment, deployment.tag)

    def _replace_database(self, deployment: Deployment, tag: str) -> str | None:
        """Replace the database with the one of ``tag`` while the inference gateways hold new requests."""
        # The hold ends by itself, also when the manager dies.
        seconds = int(min(3600.0, max(60.0, 2 * self.d.settings.swap_timeout_s)))
        problem = self._wait(
            deployment,
            lambda: self._tell_gateways(deployment, f"hold?seconds={seconds}", "a gateway does not hold requests"),
            _CONTROL_TIMEOUT_S,
        )
        if problem:
            return self._failed(problem, GATEWAY)
        self.d.event(deployment, "new requests wait while the database is replaced")
        result = self.docker.up_services(tag, [DATABASE], deps=False)
        if not result.ok:
            return self._failed(f"docker compose up failed: {result.tail()}", DATABASE)

        def reopen() -> tuple[str | None, str | None]:
            databases = [c.info for c in self.docker.project_containers() if c.service == DATABASE]
            before = set(deployment.previous_container_ids)
            for info in databases:
                problem = start_failure(DATABASE, info) if info.id not in before else None
                if problem:
                    return problem, None
            if not any(info.running and info.health in (None, "healthy") for info in databases):
                return None, "the database is not ready yet"
            problem, waiting = self._tell_gateways(deployment, "ready", "a gateway does not reach the database yet")
            if waiting:
                return problem, waiting
            return self._tell_gateways(deployment, "release", "a gateway cannot read the spend limits yet")

        problem = self._wait(deployment, reopen, self.d.settings.swap_timeout_s)
        if problem:
            return self._failed(problem, DATABASE)
        self.d.event(deployment, "the database answers: new requests go on")
        return None

    def _webservice(self, deployment: Deployment) -> str | None:
        service = self.d.settings.scale_service
        if service not in self.docker.services():
            return None
        result = self.docker.up_services(deployment.tag, [service], scale=self._scale([service]), deps=False)
        if not result.ok:
            return self._failed(f"docker compose up failed: {result.tail()}", service)
        # It brings the database up to the new version before it answers.
        return self._wait(
            deployment,
            lambda: self.core.check_services(deployment, [service]),
            self.d.settings.core_verify_timeout_s,
        )

    def _gateway(self, deployment: Deployment) -> str | None:
        if GATEWAY not in deployment.rolling_services:
            return None
        problem = self._start_copies(deployment, GATEWAY)
        if problem:
            return problem

        def reaches_database() -> tuple[str | None, str | None]:
            # The health check of a gateway does not use the database: ask before requests reach only new ones.
            _, new = self._copies(deployment, GATEWAY)
            running = [info for info in new if info.running]
            return self._tell(running, "ready", "a new gateway does not reach the database yet")

        problem = self._wait(deployment, reaches_database, self.d.settings.swap_timeout_s)
        if problem:
            return self._failed(problem, GATEWAY)
        old, _ = self._copies(deployment, GATEWAY)
        self._take_out(deployment, GATEWAY, old)
        return None

    def _other_services(self, deployment: Deployment) -> str | None:
        services = [service for service in self.docker.services() if service not in _SEPARATE]
        result = self.docker.up_services(
            deployment.tag, services, scale=self._scale(services), deps=False, remove_orphans=True
        )
        if not result.ok:
            return self._failed(f"docker compose up failed: {result.tail()}")
        return None

    # ------------------------------------------------------------------ Copies

    def _start_copies(self, deployment: Deployment, service: str) -> str | None:
        """Start the new version of a service next to the running copies, and wait until it is healthy."""
        old, new = self._copies(deployment, service)
        if not new:
            # Compose would start a stopped copy again instead of a new one.
            for info in old:
                if not info.running:
                    self.docker.remove_container(info.id)
            old = [info for info in old if info.running]
        wanted = self.docker.replicas(service)
        result = self.docker.up_services(deployment.tag, [service], scale={service: len(old) + wanted}, recreate=False)
        if not result.ok:
            return self._failed(f"docker compose up failed: {result.tail()}", service)

        def healthy() -> tuple[str | None, str | None]:
            _, started = self._copies(deployment, service)
            for info in started:
                problem = start_failure(service, info)
                if problem:
                    return problem, None
            ready = sum(1 for info in started if info.running and info.health in (None, "healthy"))
            return None, None if ready >= wanted else f"{service} runs {ready} of {wanted} new ready copies"

        problem = self._wait(deployment, healthy, self.d.settings.core_verify_timeout_s)
        return self._failed(problem, service) if problem else None

    def _take_out(self, deployment: Deployment, service: str, copies: list[ContainerInfo]) -> None:
        """Have the copies report themselves unhealthy, so that Traefik sends them no further requests."""
        # A copy that restarts over and over gets no requests anyway, and cannot be asked.
        leaving = [info for info in copies if info.running and not info.restarting]
        if not leaving:
            return
        if service == GATEWAY:
            problem = self._wait(
                deployment,
                lambda: self._tell(leaving, "retire", "a gateway does not leave service"),
                _CONTROL_TIMEOUT_S,
            )
            if problem:
                self.d.event(deployment, f"going on although {problem}")
        else:
            for info in leaving:
                self.docker.exec_in(info.id, "touch", RETIRE_FILE)
        ids = {info.id for info in leaving}

        def reported() -> tuple[str | None, str | None]:
            healthy = [
                c
                for c in self.docker.project_containers()
                if c.info.id in ids and c.info.running and c.info.health != "unhealthy"
            ]
            return None, f"a copy of {service} still reports healthy" if healthy else None

        problem = self._wait(deployment, reported, _TAKE_OUT_TIMEOUT_S)
        if problem:
            self.d.event(deployment, f"going on although {problem}")
        self.d.sleep(_SETTLE_S)
        if service == GATEWAY:
            # What arrives from now on comes from inside the stack, for example from agents, and is not waited for.
            for info in leaving:
                self._control(info.id, "mark")

    def _copies(self, deployment: Deployment, service: str) -> tuple[list[ContainerInfo], list[ContainerInfo]]:
        """The copies of a service that ran before the deployment, and those that it started."""
        before = set(deployment.previous_container_ids)
        infos = [c.info for c in self.docker.project_containers() if c.service == service]
        return [info for info in infos if info.id in before], [info for info in infos if info.id not in before]

    def _running(self, service: str) -> list[ContainerInfo]:
        return [c.info for c in self.docker.project_containers() if c.service == service and c.info.running]

    def _tell_gateways(self, deployment: Deployment, action: str, waiting: str) -> tuple[str | None, str | None]:
        """Ask every running inference gateway, and wait for those that ran before the deployment.

        New copies are asked as well, but not waited for: a rollback removes them, and one that fails must not stop it.
        """
        old, new = self._copies(deployment, GATEWAY)
        for info in new:
            if info.running:
                self._control(info.id, action)
        return self._tell([info for info in old if info.running and not info.restarting], action, waiting)

    def _scale(self, services: list[str]) -> dict[str, int]:
        scaled = (self.d.settings.scale_service, GATEWAY)
        return {service: self.docker.replicas(service) for service in services if service in scaled}

    # ------------------------------------------------------------------ The inference gateway

    def _control(self, container_id: str, action: str) -> dict | None:
        """Ask the inference gateway in a container. None when it did not do it."""
        command = ["wget", "-q", "-T", "15", "-O", "-"]
        if action not in ("status", "ready"):
            command += ["--post-data", ""]
        result = self.docker.exec_in(container_id, *command, _GATEWAY_CONTROL + action)
        if not result.ok:
            return None
        try:
            answer = json.loads(result.stdout)
        except ValueError:
            return None
        return answer if isinstance(answer, dict) else None

    def _tell(self, copies: list[ContainerInfo], action: str, waiting: str) -> tuple[str | None, str | None]:
        """Ask every copy, and wait with ``waiting`` while one of them does not do it."""
        answered = [self._control(info.id, action) is not None for info in copies]
        return None, None if all(answered) else waiting

    def release(self) -> None:
        """Let held requests go on. A hold also ends by itself."""
        for info in self._running(GATEWAY):
            self._control(info.id, "release")

    # ------------------------------------------------------------------ After the checks

    def commit(self, deployment: Deployment) -> None:
        """The new version passed its checks: there is no rollback from here on. End the old copies."""
        deployment.verified_at = self.d.now()
        self.d.event(deployment, "the new version passed its checks")
        self.d.store.save(deployment)
        self.finish(deployment)

    def finish(self, deployment: Deployment) -> None:
        """Wait until the old copies finished their work, remove them, and end the deployment."""
        unchanged = self.core.replaced_nothing(deployment)
        self._end_copies(deployment, self._replaced(deployment, GATEWAY), self._replaced(deployment, RATE_GATEWAY))
        if unchanged:
            self.d.finish(deployment, Outcome.UNCHANGED, message="every service already runs this version")
        else:
            self.d.finish(deployment, Outcome.SUCCEEDED, message=f"now running tag {deployment.tag}")

    def _replaced(self, deployment: Deployment, service: str) -> list[ContainerInfo]:
        """The old copies of a service that new ones took over from."""
        old, new = self._copies(deployment, service)
        return old if new else []

    def _end_copies(
        self,
        deployment: Deployment,
        gateways: list[ContainerInfo],
        rate_gateways: list[ContainerInfo],
        *,
        wait_for_silent: bool = True,
    ) -> None:
        """Remove copies that left service, once the gateways among them finished their requests, jobs and batches.

        Without ``wait_for_silent``, a gateway that does not say what it works on is removed without a wait.
        """
        if not gateways and not rate_gateways:
            return
        if deployment.retiring_since is None:
            deployment.retiring_since = self.d.now()
        self.d.store.save(deployment)
        budget = Budget(self.d, self.d.settings.core_drain_timeout_s, deployment.retiring_since)
        while gateways:
            self.d.check_stop()
            busy = self._busy(gateways, wait_for_silent)
            if not busy:
                break
            if budget.exhausted():
                self.d.event(deployment, f"still busy after {int(budget.limit_s)} s, cutting: {busy}")
                break
            self.d.progress(deployment, f"waiting for the gateway that leaves: {busy}")
            self.d.pause()
        self.d.store.save(deployment)
        for info in gateways:
            self._remove(info)
        # Last, because requests to the gateways pass through it.
        for info in rate_gateways:
            self._remove(info, _RATE_GATEWAY_GRACE_S)

    def _busy(self, gateways: list[ContainerInfo], wait_for_silent: bool) -> str:
        """What the gateways that leave still work on, or an empty string."""
        ids = {info.id for info in gateways}
        counts: Counter[str] = Counter()
        for container in self.docker.project_containers():
            info = container.info
            if info.id not in ids or not info.running or info.restarting:
                continue
            status = self._control(info.id, "status")
            if status is None:
                if wait_for_silent:
                    counts["gateway(s) that do not answer"] += 1
                continue
            if not status.get("retired"):
                # It was restarted, and is back in service: take it out again.
                self._control(info.id, "retire")
                self._control(info.id, "mark")
                counts["gateway(s) back in service"] += 1
            for name, label in (("waiting", "request(s)"), ("jobs", "job(s)"), ("batches", "batch(es)")):
                counts[label] += int(status.get(name) or 0)
        return ", ".join(f"{count} {label}" for label, count in counts.items() if count)

    def _remove(self, info: ContainerInfo, grace_s: int | None = None) -> None:
        for result in (self.docker.stop_container(info.id, grace_s), self.docker.remove_container(info.id)):
            if not result.ok:
                logger.warning("The copy %s was not removed: %s", info.id[:12], result.tail(2))
                return

    # ------------------------------------------------------------------ Rollback

    def roll_back(self, deployment: Deployment, tag: str) -> str | None:
        """Bring back what ran before, cutting as little as possible. Returns what is wrong, or None.

        The compose commands use the compose file that ran before, and ``tag`` names the images that ran before.
        """
        before = set(deployment.previous_container_ids)
        containers = self.docker.project_containers()
        if DATABASE in deployment.rolling_services and self._gone(deployment, containers, DATABASE):
            problem = self._replace_database(deployment, tag)
            if problem:
                return problem
        else:
            self.release()

        leaving: dict[str, list[ContainerInfo]] = {GATEWAY: [], RATE_GATEWAY: []}
        # Services without enough old copies left are replaced as in a plain rollback.
        plain: list[str] = []
        for service in (GATEWAY, RATE_GATEWAY):
            old, new = self._copies(deployment, service)
            if len(old) < self.docker.replicas(service):
                plain.append(service)
                continue
            problem = self._bring_back(deployment, service, old)
            if problem:
                return problem
            self._take_out(deployment, service, new)
            leaving[service] = new

        others = [service for service in self.docker.services() if service not in _SEPARATE]
        replaced = any(c.service not in _SEPARATE and c.info.id not in before for c in containers) or any(
            self._gone(deployment, containers, service) for service in others
        )
        if replaced or plain:
            services = [s for s in self.docker.services() if s not in _SEPARATE or s in plain]
            result = self.docker.up_services(
                tag, services, scale=self._scale(services), deps=False, remove_orphans=True
            )
            if not result.ok:
                return f"docker compose up failed: {result.tail()}"
        ignore = frozenset(info.id for copies in leaving.values() for info in copies)
        problem = self.core.wait_until_ready(deployment, ignore=ignore)
        if problem:
            return problem
        # The new copies served for a moment at most, and one of them may be the reason for the rollback.
        self._end_copies(deployment, leaving[GATEWAY], leaving[RATE_GATEWAY], wait_for_silent=False)
        return None

    def _gone(self, deployment: Deployment, containers: list[ProjectContainer], service: str) -> bool:
        """Whether copies of a service that ran before do not run any more.

        Compose can remove a container and then fail to make the new one, so no new copy does not mean no change.
        """
        before = set(deployment.previous_container_ids)
        kept = sum(1 for c in containers if c.service == service and c.info.id in before and c.info.running)
        return kept < self.docker.replicas(service)

    def _bring_back(self, deployment: Deployment, service: str, copies: list[ContainerInfo]) -> str | None:
        """Put the old copies of a service back into service."""
        for info in copies:
            if not info.running:
                self.docker.start_container(info.id)
        wanted = self.docker.replicas(service)

        def back() -> tuple[str | None, str | None]:
            old, _ = self._copies(deployment, service)
            running = [info for info in old if info.running]
            if service == GATEWAY:
                self._tell(running, "resume", "")
            else:
                for info in running:
                    self.docker.exec_in(info.id, "rm", "-f", RETIRE_FILE)
            healthy = sum(1 for info in running if info.health in (None, "healthy"))
            return None, None if healthy >= wanted else f"{service} runs {healthy} of {wanted} old ready copies"

        problem = self._wait(deployment, back, self.d.settings.swap_timeout_s)
        return self._failed(problem, service) if problem else None

    # ------------------------------------------------------------------ Waiting

    def _wait(self, deployment: Deployment, check: _Check, limit_s: float) -> str | None:
        """Ask ``check`` until it has nothing to wait for. Returns what is wrong, or None."""
        deadline = self.d.clock() + limit_s
        while True:
            self.d.check_stop()
            problem, waiting = check()
            if problem:
                return problem
            if waiting is None:
                return None
            if self.d.clock() >= deadline:
                return f"not ready after {int(limit_s)} s: {waiting}"
            self.d.progress(deployment, f"waiting: {waiting}")
            self.d.pause()

    def _failed(self, problem: str, *services: str) -> str:
        """Note which services the problem is about, so that their log goes into the record."""
        self.core.note_failing(list(services))
        return problem
