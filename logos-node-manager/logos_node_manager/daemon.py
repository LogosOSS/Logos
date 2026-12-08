"""The long-running part of the manager.

The daemon takes the queued deployments from the state directory, oldest first and one at a time. Whoever wants a
deployment writes a record: the command line does, and so does the intake of the Logos link, which asks the Logos of the
host for orders. The daemon finds the record on its next pass.

Between the deployments the daemon lets the self-update do its part (see ``self_update``). While a helper replaces the
manager, no deployment starts. With no deployment queued, it also downloads early the images of a deployment that Logos
announced, and reports to Logos how that download stands.
"""

from __future__ import annotations

import logging
import threading
from pathlib import Path

from logos_node_manager import __version__
from logos_node_manager.config import Settings
from logos_node_manager.deployer import Deployer
from logos_node_manager.docker_ops import Docker, describe_registry_login
from logos_node_manager.errors import Interrupted
from logos_node_manager.logos_link import DownloadState, LogosLink
from logos_node_manager.self_update import SelfUpdater
from logos_node_manager.state import Deployment, StateStore

logger = logging.getLogger(__name__)

# The heartbeat comes from its own thread, so ``ping`` still answers during a deployment that takes many minutes.
HEARTBEAT_INTERVAL_S = 5.0
# A phase is tried this many times in a row when the manager itself fails in it. After the last attempt the deployer
# decides how to end.
MAX_ATTEMPTS = 3
RETRY_DELAY_S = 10.0


class Daemon:
    def __init__(
        self,
        settings: Settings,
        store: StateStore,
        deployer: Deployer,
        stop: threading.Event,
        *,
        docker: Docker | None = None,
        registry_login_file: Path | None = None,
        retry_delay_s: float = RETRY_DELAY_S,
        link: LogosLink | None = None,
        updater: SelfUpdater | None = None,
    ) -> None:
        self._settings = settings
        self._store = store
        self._deployer = deployer
        self._stop = stop
        self._docker = docker
        self._registry_login_file = registry_login_file
        self._retry_delay_s = retry_delay_s
        self._link = link
        self._updater = updater

    def run(self) -> None:
        """Process deployments until the stop event is set."""
        self._store.ensure()
        self._store.touch_heartbeat()
        beat = threading.Thread(target=self._heartbeat, name="heartbeat", daemon=True)
        beat.start()
        self._log_start()
        if self._link is not None:
            self._link.start()
        try:
            while not self._stop.is_set():
                self._report_endings()
                deployment = self._store.next_unfinished()
                if self._self_update(pending=deployment is not None):
                    self._stop.wait(self._settings.loop_interval_s)
                elif deployment is not None:
                    self._process(deployment)
                elif not self._prefetch():
                    self._stop.wait(self._settings.loop_interval_s)
        finally:
            self._stop.set()
            beat.join(timeout=2.0)
            if self._link is not None:
                self._link.join()
        logger.info("Node manager stopped")

    def _report_endings(self) -> None:
        """Report the deployments that ended. A problem here never stops the deployments."""
        try:
            self._deployer.report_pending()
        except Interrupted:
            return
        except Exception:  # noqa: BLE001 - a notification must not stop the deployments
            logger.exception("The endings of the deployments could not be reported")

    def _self_update(self, *, pending: bool) -> bool:
        """Let the self-update do its part. True while a helper has the swap, so that no deployment may start."""
        updater = self._updater
        if updater is None:
            return False
        try:
            return updater.step(deployments_pending=pending)
        except Exception:  # noqa: BLE001 - the update must never stop the deployments
            logger.exception("The self-update could not be looked at")
            return False

    def _prefetch(self) -> bool:
        """Download early what Logos announced, if it announced something new. True if it tried.

        Logos is told when the download starts and how it ends. A problem here fails nothing: the deployment downloads
        the images itself and reports what goes wrong.
        """
        link = self._link
        announced = link.take_prefetch() if link is not None else None
        if announced is None:
            return False
        link.report_download(announced.id, DownloadState.DOWNLOADING)
        try:
            problem = self._deployer.prefetch(announced.tag)
        except Exception as exc:  # noqa: BLE001 - an early download must never stop the deployments
            logger.warning("The early download of tag %s failed", announced.tag, exc_info=True)
            problem = str(exc)
        if problem is None:
            link.report_download(announced.id, DownloadState.DOWNLOADED)
        else:
            link.report_download(announced.id, DownloadState.FAILED, problem)
        return True

    def _heartbeat(self) -> None:
        while not self._stop.wait(HEARTBEAT_INTERVAL_S):
            try:
                self._store.touch_heartbeat()
            except OSError:
                logger.warning("The heartbeat file could not be written", exc_info=True)

    def _process(self, deployment: Deployment) -> None:
        logger.info(
            "Processing deployment %s (tag %s, phase %s)", deployment.id, deployment.tag, deployment.phase.value
        )
        try:
            finished = self._deployer.process(deployment)
        except Interrupted:
            logger.info("Stopping. Deployment %s continues at the next start.", deployment.id)
            return
        except Exception as exc:  # noqa: BLE001 - one broken deployment must not stop the loop
            self._record_error(deployment, exc)
            return
        self._store.prune()
        if self._updater is not None:
            # A deployment that ended well may be followed by an update of the manager, if the host is set to.
            self._updater.after_deployment(finished or deployment)

    def _record_error(self, deployment: Deployment, exc: Exception) -> None:
        """Count an unexpected error. The deployment is tried again, and after the last attempt the deployer ends it."""
        logger.exception("Deployment %s hit an unexpected error", deployment.id)
        record = self._store.load(deployment.id) or deployment
        record.attempts += 1
        if record.attempts >= MAX_ATTEMPTS:
            self._deployer.give_up(record, exc)
        else:
            self._store.save(record)
        if not record.finished:
            self._stop.wait(self._retry_delay_s * record.attempts)

    def _log_start(self) -> None:
        s = self._settings
        logger.info(
            "Node manager %s started on a %s host: project %s in %s%s",
            __version__,
            s.kind,
            s.project_name,
            s.project_dir,
            f", service {s.service}, container {s.container}" if s.kind == "worker" else "",
        )
        if self._docker is not None:
            logger.info("Docker: %s", self._docker.versions())
        if self._registry_login_file is not None:
            logger.info("%s", describe_registry_login(self._registry_login_file))
        compose = getattr(self._deployer, "compose", None)
        if compose is not None:
            logger.info("Compose file: %s", compose.describe())
        if self._updater is not None:
            logger.info("Self-update: %s", self._updater.describe())
        # With the compose file from the tag, the file of the host is not needed, and a deployment only falls back to it
        # when the image of a tag carries none.
        needed = (s.env_file,) if compose is not None and compose.enabled() else (s.compose_file, s.env_file)
        for path in needed:
            if not path.is_file():
                logger.warning("%s does not exist; deployments fail until it does", path)
        if s.logos_enabled:
            logger.info("Orders come from %s, which gets the reports of the deployments it ordered", s.logos_url)
        else:
            logger.info(
                "NODE_MANAGER_LOGOS_URL or the key for orders is empty (NODE_MANAGER_DEPLOYER_KEY on a core host, "
                "NODE_MANAGER_NODE_KEY on a worker): only the command line gives orders"
            )
        if s.kind == "agent_worker":
            logger.info("Agent worker: deploying the runner, workspace and relays on the dedicated engine")
            return
        if s.kind == "core":
            logger.info(
                "A core host: no drain, rollback to the images that ran before; %s must answer after a deployment",
                s.core_health_url or "no address",
            )
            return
        if s.orchestrator_url and s.node_key:
            logger.info("The end of a deployment is reported to %s", s.orchestrator_url)
        else:
            logger.info(
                "NODE_MANAGER_ORCHESTRATOR_URL or NODE_MANAGER_NODE_KEY is missing: "
                "the end of a deployment is not reported"
            )
        if not s.drain_enabled:
            logger.info("Draining is switched off: a deployment replaces the container at once")
        elif s.orchestrator_url and s.node_key:
            logger.info(
                "Draining is enabled: the node is cordoned at %s before the container is replaced", s.orchestrator_url
            )
        else:
            logger.warning(
                "Draining is enabled, but NODE_MANAGER_ORCHESTRATOR_URL or NODE_MANAGER_NODE_KEY is missing: "
                "a deployment replaces the container without draining the node"
            )
