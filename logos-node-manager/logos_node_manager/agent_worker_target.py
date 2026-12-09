"""Deploy the worker and its relays together on the dedicated agent engine."""

from __future__ import annotations

from logos_node_manager.core_target import CoreTarget
from logos_node_manager.docker_ops import ProjectContainer
from logos_node_manager.state import Deployment, FailureKind, Phase

WORKSPACE = "workspace-image"
MODEL_RELAYS = {"logos-agent-gateway", "logos-agent-remote-gateway"}
RELAYS = MODEL_RELAYS | {"logos-agent-egress-proxy"}
WORKER_SERVICES = {"agent-worker"} | RELAYS


class AgentWorkerTarget(CoreTarget):
    # The worker pins its images by the digests of the ordered build, not by the tag, so the images kept under the
    # rollback tag would not be the ones that start. A failed worker ends as failed and is deployed again from Logos.
    can_roll_back = False
    no_rollback = "Fix the cause and redeploy the agent worker from Logos."

    def swap(self, deployment: Deployment) -> None:
        # A first start may leave the runner created but stopped while a relay or the workspace job is coming up.
        # Compose up is idempotent and can finish that partial start with the same project and saved image pins.
        deadline = self.d.clock() + self.d.settings.swap_timeout_s
        while True:
            self.d.check_stop()
            result = self.docker.up_project(deployment.tag, 1)
            if result.ok:
                self.d.advance(deployment, Phase.VERIFYING, f"checking the agent worker for tag {deployment.tag}")
                return
            if self.d.clock() >= deadline:
                self.fail_over(deployment, FailureKind.SWAP_FAILED, f"docker compose up failed: {result.tail()}")
                return
            self.d.progress(deployment, f"retrying docker compose up: {result.tail(2)}")
            self.d.pause()

    def _check(self, deployment: Deployment) -> tuple[str | None, str | None]:
        services = set(self.docker.services())
        missing = (WORKER_SERVICES | {WORKSPACE}) - services
        if missing:
            return f"the compose bundle lacks required services: {', '.join(sorted(missing))}", None

        images = deployment.agent_image_env
        runner = f"{images['REGISTRY']}/logos-agent@sha256:{images['LOGOS_AGENT_IMAGE_SHA256']}"
        workspace = f"{images['REGISTRY']}/logos-agent-workspace@sha256:{images['LOGOS_AGENT_WORKSPACE_IMAGE_SHA256']}"
        relay = images.get("LOGOS_AGENT_MODEL_RELAY_IMAGE", runner)
        expected = dict.fromkeys(MODEL_RELAYS, relay)
        expected.update({"agent-worker": runner, "logos-agent-egress-proxy": runner, WORKSPACE: workspace})
        by_service: dict[str, list[ProjectContainer]] = {}
        for container in self.docker.project_containers():
            by_service.setdefault(container.service, []).append(container)
            info = container.info
            if (
                container.service == WORKSPACE
                and info.image_ref == workspace
                and info.status == "exited"
                and info.exit_code
            ):
                self._failing = [WORKSPACE]
                return f"{WORKSPACE} exited with code {info.exit_code}", None
        self._failing = sorted(
            service
            for service in services
            if not self._ready(service, by_service.get(service, []), expected.get(service))
        )
        if self._failing:
            return None, f"waiting for the selected images and service health: {', '.join(self._failing)}"
        return None, None

    @staticmethod
    def _ready(service: str, containers: list[ProjectContainer], image: str | None) -> bool:
        if len(containers) != 1:
            return False
        info = containers[0].info
        if image and info.image_ref != image:
            return False
        if service == WORKSPACE:
            return info.status == "exited" and info.exit_code == 0
        return info.running and info.health == "healthy"

    def clean_up(self, deployment: Deployment) -> None:
        """The workspace job holds the pinned image. Session containers and caches belong to the runner."""
