"""The core target: replace the services of the Logos compose project on a core host.

A core deployment pulls the images of every service for the tag, checks that the host has the source of every bind
mount the new compose file needs, lets Compose replace the services whose image or configuration changed, and checks
that all services run and that Logos answers. There is no drain: the core has no node to cordon.

Before it changes anything, the deployment keeps the images that run under a local tag (``ROLLBACK_TAG``). If Compose
fails to replace the services or the check fails, the deployment starts those images again with the compose file that
ran before them and checks them the same way. It ends as ``rolled_back``, or as a failed rollback when the previous
version does not come up either. The core is then never left without a running Logos by a release that does not start.

A rollback is not a restore: the new webservice may already have changed the database structure when it started. Its
migrations add to the structure, so the previous version usually runs on it, and its own check decides. A deployment
that cannot roll back, because the images could not be kept or the compose file that ran before is unknown, ends as
``failed`` as before, and a person decides: fix forward, or restore a backup.

The manager that runs this sits outside the compose project it replaces. Otherwise the ``up`` would restart the manager
in the middle of its own deployment.
"""

from __future__ import annotations

import logging
import urllib.error
import urllib.request
from pathlib import Path
from typing import TYPE_CHECKING, Callable

from logos_node_manager.docker_ops import ProjectContainer, ProjectDocker
from logos_node_manager.errors import DockerError
from logos_node_manager.state import Deployment, FailureKind, Outcome, Phase

if TYPE_CHECKING:
    from logos_node_manager.deployer import Deployer

logger = logging.getLogger(__name__)

# The saved log of failed services is limited, so the record stays small.
MAX_LOG_CHARS = 6000
NO_ROLLBACK = (
    "The core could not roll back automatically: some services may run the new version and some the old one. "
    "Fix the cause and deploy again, or restore a backup."
)
_HEALTH_PROBE_TIMEOUT_S = 10.0


def probe_url(url: str) -> bool:
    """Whether the address answers with a success status."""
    try:
        with urllib.request.urlopen(url, timeout=_HEALTH_PROBE_TIMEOUT_S) as response:  # noqa: S310 - http(s) only
            return 200 <= response.status < 300
    except (urllib.error.URLError, OSError, ValueError):
        return False


class CoreTarget:
    can_roll_back = True
    no_rollback = NO_ROLLBACK

    def __init__(
        self, deployer: "Deployer", docker: ProjectDocker, *, probe: Callable[[str], bool] = probe_url
    ) -> None:
        self.d = deployer
        self.docker = docker
        self._probe = probe
        # The services that the last check found wrong, for the log that goes into the record.
        self._failing: list[str] = []

    # ------------------------------------------------------------------ Early download

    def prefetch(self, tag: str) -> str | None:
        """Nothing to do: the core gets its order first, so there is no wait to use for a download."""
        return None

    # ------------------------------------------------------------------ Steps

    def begin(self, deployment: Deployment) -> None:
        """Note which containers run now and keep their images for a rollback. Nothing that runs changes.

        The check tells the new containers from the old ones by these ids. This step runs again after a restart only
        while the record is still queued, so the images it keeps are always the ones that ran before the deployment.
        """
        containers = self.docker.project_containers()
        deployment.previous_container_ids = [container.info.id for container in containers]
        running = sum(1 for container in containers if container.info.running)
        deployment.rollback_images_kept = False
        if containers and self.can_roll_back:
            try:
                deployment.previous_tag = self.docker.keep_for_rollback(containers) or ""
                deployment.rollback_images_kept = True
            except DockerError as exc:
                self.d.event(deployment, f"no rollback is possible for this deployment: {exc}")
        self._settle_previous_compose(deployment)
        self.d.advance(
            deployment,
            Phase.PULLING,
            f"{running} of {len(containers)} container(s) run now; deploying tag {deployment.tag}",
        )

    def _settle_previous_compose(self, deployment: Deployment) -> None:
        """Find the compose file that ran before, unless the deployment already knows it.

        The file the manager noted after the last good deployment comes first. A manager that did not note one yet
        takes the file of the last good deployment on record. With compose files from the tag switched off, the host
        file ran. When it stays unknown which file ran, the deployment cannot roll back.
        """
        compose = self.d.compose
        if not deployment.rollback_images_kept or compose is None or not compose.enabled():
            return
        if deployment.previous_compose_file:
            return
        for record in reversed(self.d.store.all()):
            if record.id == deployment.id or record.outcome not in (Outcome.SUCCEEDED, Outcome.UNCHANGED):
                continue
            if not record.compose_file:
                # That deployment ran with the compose file of the host.
                return
            if Path(record.compose_file).is_file():
                deployment.previous_compose_file = record.compose_file
                return
            break
        deployment.rollback_images_kept = False
        self.d.event(deployment, "no rollback is possible for this deployment: the compose file that ran is unknown")

    def pull(self, deployment: Deployment) -> None:
        result = self.docker.pull_project(deployment.tag)
        if not result.ok:
            self.d.finish(
                deployment,
                Outcome.FAILED,
                FailureKind.PULL_FAILED,
                f"docker compose pull failed: {result.tail()}. The running services were not touched.",
            )
            return
        try:
            missing = self.docker.missing_bind_sources(deployment.tag)
        except DockerError as exc:
            self.d.finish(
                deployment,
                Outcome.FAILED,
                FailureKind.PULL_FAILED,
                f"the bind mounts of tag {deployment.tag} could not be checked: {exc}. "
                "The running services were not touched.",
            )
            return
        if missing:
            self.d.finish(
                deployment,
                Outcome.FAILED,
                FailureKind.PULL_FAILED,
                f"tag {deployment.tag} mounts paths that do not exist on this host: {', '.join(missing)}. "
                "Create them and deploy again. The running services were not touched.",
            )
            return
        self.d.advance(deployment, Phase.DRAINING, f"pulled the images for tag {deployment.tag}")

    def drain(self, deployment: Deployment) -> None:
        """The core has no node to cordon: the phase passes at once."""
        self.d.advance(deployment, Phase.SWAPPING)

    def swap(self, deployment: Deployment) -> None:
        replicas = self.docker.replicas()
        result = self.docker.up_project(deployment.tag, replicas)
        if not result.ok:
            self._failing = []
            self.fail_over(deployment, FailureKind.SWAP_FAILED, f"docker compose up failed: {result.tail()}")
            return
        if self._replaced_nothing(deployment):
            # Compose found nothing to replace. That does not show that the services are fine: a deployment that failed
            # its checks leaves the same containers behind. So the checks run all the same, and the deployment ends as
            # ``unchanged`` if they pass. The ids are those of the start of this deployment, so a step that is repeated
            # after the replacement cannot take the new containers for old ones.
            self.d.advance(
                deployment, Phase.VERIFYING, "no service needed replacing; checking that all of them are ready"
            )
            return
        self.d.advance(deployment, Phase.VERIFYING, f"started the services for tag {deployment.tag}")

    def verify(self, deployment: Deployment) -> None:
        """Wait until every service runs, Logos answers, and all of it holds for the stability window."""
        problem = self._wait_until_ready(deployment)
        if problem:
            self._fail(deployment, problem)
        elif self._replaced_nothing(deployment):
            self.d.finish(deployment, Outcome.UNCHANGED, message="every service already runs this version")
        else:
            self.d.finish(deployment, Outcome.SUCCEEDED, message=f"now running tag {deployment.tag}")

    def _wait_until_ready(self, deployment: Deployment) -> str | None:
        """Wait until the project is ready for the stability window. Returns what is wrong, or None when it is ready."""
        d = self.d
        settings = d.settings
        deadline = d.clock() + settings.core_verify_timeout_s
        ready_since: float | None = None
        while True:
            d.check_stop()
            problem, waiting = self._check(deployment)
            if problem:
                return problem
            if waiting is None:
                now = d.clock()
                ready_since = now if ready_since is None else ready_since
                if now - ready_since >= settings.stability_window_s:
                    return None
            else:
                ready_since = None
                if d.clock() >= deadline:
                    return f"not ready after {int(settings.core_verify_timeout_s)} s: {waiting}"
                d.progress(deployment, f"waiting: {waiting}")
            d.pause()

    def _replaced_nothing(self, deployment: Deployment) -> bool:
        before = set(deployment.previous_container_ids)
        return bool(before) and {container.info.id for container in self.docker.project_containers()} == before

    def _fail(self, deployment: Deployment, reason: str) -> None:
        deployment.failure_logs = self.capture_logs()
        self.fail_over(deployment, FailureKind.VERIFY_FAILED, reason)

    def _check(self, deployment: Deployment) -> tuple[str | None, str | None]:
        """What is wrong with the project, and what it still waits for. ``(None, None)`` means it is ready.

        Containers that are new since the start of the deployment must not have restarted: the restart policy brings a
        crashing service back, so a count above zero means it crashed while it started. A container that was there
        before keeps whatever count it had. A new container that reports ``unhealthy`` failed its own start. One that
        was there before may only be slow for a moment: it is waited for, and fails the deployment at the time limit.
        """
        settings = self.d.settings
        before = set(deployment.previous_container_ids)
        containers = self.docker.project_containers()
        by_service: dict[str, list[ProjectContainer]] = {}
        for container in containers:
            by_service.setdefault(container.service, []).append(container)

        failing: list[str] = []
        problem: str | None = None
        for container in containers:
            info = container.info
            fresh = info.id not in before
            name = container.service or info.id[:12]
            if fresh and (info.status in ("exited", "dead") and info.exit_code != 0):
                problem = problem or f"{name} exited with code {info.exit_code}"
            elif fresh and (info.restarting or info.restart_count > 0):
                problem = problem or f"{name} restarted {info.restart_count} time(s)"
            elif fresh and info.health == "unhealthy":
                problem = problem or f"the health check reports {name} as unhealthy"
            else:
                continue
            failing.append(container.service)
        if problem:
            self._failing = [service for service in dict.fromkeys(failing) if service]
            return problem, None

        waiting: list[str] = []
        for service in self.docker.services():
            wanted = self.docker.replicas(service)
            ready = sum(
                1
                for container in by_service.get(service, [])
                if container.info.running and container.info.health in (None, "healthy")
            )
            if ready < wanted:
                waiting.append(f"{service} runs {ready} of {wanted} ready cop{'y' if wanted == 1 else 'ies'}")
        if not waiting and settings.core_health_url and not self._probe(settings.core_health_url):
            waiting.append(f"{settings.core_health_url} does not answer yet")
        self._failing = [text.split(" ", 1)[0] for text in waiting if not text.startswith("http")]
        return None, "; ".join(waiting) if waiting else None

    def fail_over(self, deployment: Deployment, kind: FailureKind, reason: str) -> None:
        """Start the version that ran before, or end as failed when the deployment cannot roll back."""
        deployment.failure = kind
        deployment.message = reason
        if not deployment.rollback_images_kept:
            self.d.finish(deployment, Outcome.FAILED, kind, f"{reason}. {self.no_rollback}")
            return
        self.d.advance(deployment, Phase.ROLLING_BACK, f"{reason}; starting the version that ran before")

    def roll_back(self, deployment: Deployment) -> None:
        """Start the kept images with the compose file that ran before them, and check them like a new version.

        Safe to repeat: Compose replaces only what differs from the previous version.
        """
        d = self.d
        reason = deployment.message.rstrip(".") if deployment.message else "the deployment failed"
        if not deployment.rollback_images_kept:
            d.finish(deployment, Outcome.FAILED, FailureKind.ROLLBACK_FAILED, f"{reason}. {self.no_rollback}")
            return
        previous = Path(deployment.previous_compose_file) if deployment.previous_compose_file else None
        if previous is not None and not previous.is_file():
            d.finish(
                deployment,
                Outcome.FAILED,
                FailureKind.ROLLBACK_FAILED,
                f"{reason}. The compose file that ran before is gone: {previous}. {self.no_rollback}",
            )
            return
        self.docker.use_compose(previous)
        result = self.docker.up_project(self.docker.rollback_tag(deployment.previous_tag), self.docker.replicas())
        problem = f"docker compose up failed: {result.tail()}" if not result.ok else self._wait_until_ready(deployment)
        if problem:
            deployment.failure_logs = deployment.failure_logs or self.capture_logs()
            d.finish(
                deployment,
                Outcome.FAILED,
                FailureKind.ROLLBACK_FAILED,
                f"{reason}. The rollback failed too: {problem}. {self.no_rollback}",
            )
            return
        version = f"tag {deployment.previous_tag}" if deployment.previous_tag else "the version that ran before"
        d.finish(deployment, Outcome.ROLLED_BACK, deployment.failure, f"{reason}. Rolled back to {version}.")

    def before_finish(self, deployment: Deployment) -> None:
        """The core holds nothing that has to be given back."""

    def capture_logs(self) -> str:
        """The end of the log of the services that failed. Never raises."""
        try:
            return self.docker.service_logs(self._failing, 30)[-MAX_LOG_CHARS:]
        except Exception:  # noqa: BLE001 - the log is a bonus; it must never hide the real failure
            logger.warning("The log of the failed services could not be read", exc_info=True)
            return ""

    # ------------------------------------------------------------------ Clean-up

    def clean_up(self, deployment: Deployment) -> None:
        """Prune unused core images; keep the workspace configured on a legacy core runner available."""
        if deployment.outcome is not Outcome.SUCCEEDED:
            return
        try:
            pruned = self.docker.prune_images()
            if not pruned.ok:
                logger.warning("Deployment %s: the unused images were not removed: %s", deployment.id, pruned.tail(2))
            for container in self.docker.project_containers():
                reference = container.info.workspace_image
                if container.service == "logos-agent" and container.info.running and reference:
                    pulled = self.docker.pull_image(reference)
                    if not pulled.ok:
                        logger.warning("Deployment %s: %s was not pulled: %s", deployment.id, reference, pulled.tail(2))
        except Exception:  # noqa: BLE001 - the deployment is over; a clean-up problem must not change its result
            logger.warning("Deployment %s: the clean-up failed", deployment.id, exc_info=True)
