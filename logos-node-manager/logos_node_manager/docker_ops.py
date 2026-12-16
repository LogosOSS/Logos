"""The Docker operations of a deployment, as typed calls.

Compose stays the one place that defines the worker container (GPUs, volumes, limits), so the manager recreates the
container with ``docker compose up`` and never rebuilds that definition through the Docker API.

Two rules hold for everything in this module:

* ``docker compose config`` prints the resolved environment, secrets included. It is called with ``--images`` and
  ``--hash``, which print image names and a hash, and with ``--format json`` for the check of the bind mounts and for
  a rolling deployment of a core, whose output is read in memory for the mounts, images, container names and Traefik
  labels only. No output of it is logged or stored.
* The requested image tag reaches Compose as the ``IMAGE_TAG`` process variable. A variable in the process environment
  beats the same variable in the ``.env`` file, so a later rewrite of that file cannot change what an earlier request
  deploys.
"""

from __future__ import annotations

import json
import logging
import re
import uuid
from collections import Counter
from dataclasses import dataclass, replace
from pathlib import Path

from logos_node_manager.config import Settings
from logos_node_manager.errors import DockerError
from logos_node_manager.runner import CommandResult, Runner

logger = logging.getLogger(__name__)

# Seconds allowed for the quick engine queries: inspect, tag, remove, logs, version.
QUERY_TIMEOUT_S = 30.0
# Compose has to read and interpolate the whole file before it prints the image names.
CONFIG_TIMEOUT_S = 60.0
# The labels on which Compose keeps what a container was made from: the hash of its configuration, the project and the
# service it belongs to, and the compose files it was made from.
CONFIG_HASH_LABEL = "com.docker.compose.config-hash"
PROJECT_LABEL = "com.docker.compose.project"
SERVICE_LABEL = "com.docker.compose.service"
CONFIG_FILES_LABEL = "com.docker.compose.project.config_files"
# The labels of a container that are read: those that Traefik routes by, and those by which the images of Logos say
# what they can do.
_KEPT_LABEL_PREFIXES = ("traefik.", "io.logos.")
# The label of an image that can run next to another copy of its service while a deployment takes the other one out.
ROLLING_LABEL = "io.logos.rolling"
# What of the settings of an image changes what a container of it does. Labels and dates do not.
_RUN_SETTINGS = (
    "Env",
    "Cmd",
    "Entrypoint",
    "User",
    "WorkingDir",
    "Healthcheck",
    "StopSignal",
    "Volumes",
    "ExposedPorts",
)
# The local tag under which a core deployment keeps the images that ran before it, for its rollback. The images stay
# until the prune after the next deployment that succeeds.
ROLLBACK_TAG = "node-manager-rollback"
# What the engine says when the source of a bind mount does not exist.
_BIND_SOURCE_MISSING = "bind source path does not exist"
_NO_SUCH_IMAGE = re.compile(r"No such image|Unable to find image", re.IGNORECASE)
# Where the check of a bind mount mounts the source, in a container that is never started.
_BIND_CHECK_TARGET = "/node-manager-bind-check"
# The registry and namespace that the images come from when the ``.env`` file names none: the GHCR namespace of Logos.
# Its packages are public, so a pull needs no login.
DEFAULT_REGISTRY = "ghcr.io/logososs"


@dataclass(frozen=True)
class ContainerInfo:
    """The part of ``docker inspect`` that a deployment looks at."""

    id: str
    image_id: str
    image_ref: str
    status: str
    running: bool
    restarting: bool
    exit_code: int
    restart_count: int
    # None when the image defines no health check.
    health: str | None
    # The configuration hash that Compose put on the container when it made it, or None if there is none.
    config_hash: str | None = None
    # What Compose says about the container: the project and the service it belongs to, and the compose files (a comma
    # separated list of paths) that it was made from. None for a container that Compose did not make.
    project: str | None = None
    service: str | None = None
    config_files: str | None = None
    # Only an older core with a local session runner still needs this image after a prune.
    workspace_image: str = ""
    # The labels that Traefik routes by and those of Logos, as name and value.
    labels: tuple[tuple[str, str], ...] = ()


def split_image_ref(ref: str) -> tuple[str, str | None]:
    """Split ``registry:port/name:tag`` into the name and the tag. A digest is dropped.

    The colon of a registry port is not a tag separator: a tag colon comes after the last slash.
    """
    name = ref.split("@", 1)[0]
    colon = name.rfind(":")
    if colon > name.rfind("/"):
        return name[:colon], name[colon + 1 :]
    return name, None


def _container_from_inspect(raw: dict) -> ContainerInfo:
    state = raw.get("State") or {}
    health = (state.get("Health") or {}).get("Status")
    config = raw.get("Config") or {}
    labels = config.get("Labels") or {}
    return ContainerInfo(
        id=str(raw.get("Id") or ""),
        image_id=str(raw.get("Image") or ""),
        image_ref=str(config.get("Image") or ""),
        status=str(state.get("Status") or ""),
        running=bool(state.get("Running")),
        restarting=bool(state.get("Restarting")),
        exit_code=int(state.get("ExitCode") or 0),
        restart_count=int(raw.get("RestartCount") or 0),
        health=str(health) if health else None,
        config_hash=str(labels[CONFIG_HASH_LABEL]) if labels.get(CONFIG_HASH_LABEL) else None,
        project=str(labels[PROJECT_LABEL]) if labels.get(PROJECT_LABEL) else None,
        service=str(labels[SERVICE_LABEL]) if labels.get(SERVICE_LABEL) else None,
        config_files=str(labels[CONFIG_FILES_LABEL]) if labels.get(CONFIG_FILES_LABEL) else None,
        workspace_image=next(
            (v.partition("=")[2] for v in config.get("Env") or [] if v.startswith("LOGOS_AGENT_WORKSPACE_IMAGE=")),
            "",
        ),
        labels=tuple(
            sorted(
                (str(name), str(value)) for name, value in labels.items() if str(name).startswith(_KEPT_LABEL_PREFIXES)
            )
        ),
    )


def describe_registry_login(config_file: Path) -> str:
    """One line about the registry login the manager can see. Only names and counts, never a credential."""
    try:
        data = json.loads(config_file.read_text(encoding="utf-8"))
    except FileNotFoundError:
        return f"no Docker login file at {config_file}"
    except (OSError, ValueError) as exc:
        return f"Docker login file {config_file} is unreadable: {exc}"
    registries = len(data.get("auths") or {})
    helper = data.get("credsStore") or ""
    helpers = len(data.get("credHelpers") or {})
    note = ""
    if helper or helpers:
        note = " (a credential helper is set; the helper program is not available in this container)"
    return (
        f"Docker login file: {registries} registry login(s), credsStore={helper or 'none'}, credHelpers={helpers}{note}"
    )


class Docker:
    """The docker command line, aimed at the worker service of one compose project.

    ``all_profiles`` makes Compose see the services that belong to a profile. The service of the manager itself has one,
    and the ``.env`` file of a host may not name it.
    """

    def __init__(self, settings: Settings, runner: Runner, *, all_profiles: bool = False) -> None:
        self._settings = settings
        self._runner = runner
        self._all_profiles = all_profiles
        # The compose file the commands use. None means the one of the host, ``settings.compose_file``.
        self._compose_file: Path | None = None

    # ------------------------------------------------------------------ Compose

    def use_compose(self, path: Path | None) -> None:
        """Aim the compose commands at another compose file. ``None`` goes back to the compose file of the host."""
        self._compose_file = path

    def _compose(self, *args: str) -> list[str]:
        s = self._settings
        if self._compose_file is None:
            files = ["-f", str(s.compose_file)]
        else:
            # The file lies outside the project directory, but a relative path in it, for example the bind mounts of the
            # worker, means the project directory. Compose takes the directory of the file unless it is told.
            files = ["--project-directory", str(s.project_dir), "-f", str(self._compose_file)]
        return ["docker", "compose", "-p", s.project_name, *files, "--env-file", str(s.env_file), *args]

    def _tag_env(self, tag: str | None) -> dict[str, str] | None:
        env = {"IMAGE_TAG": tag} if tag else {}
        if self._all_profiles:
            # A variable of the process beats the one in the .env file, so this holds whatever the file says.
            env["COMPOSE_PROFILES"] = "*"
        return env or None

    def validate(self, tag: str) -> CommandResult:
        """Check that Compose accepts the compose file together with the ``.env`` file of the host.

        ``-q`` prints nothing, so no value of the configuration reaches the output. A missing variable that the file
        requires, or an error in the file, ends up in the error text.
        """
        return self._runner.run(self._compose("config", "-q"), timeout_s=CONFIG_TIMEOUT_S, env=self._tag_env(tag))

    def pull(self, tag: str) -> CommandResult:
        """Download the image of the worker service for ``tag``."""
        return self._runner.run(
            self._compose("pull", self._settings.service),
            timeout_s=self._settings.pull_timeout_s,
            env=self._tag_env(tag),
        )

    def up(self, tag: str, *, recreate: bool = False, pull_never: bool = False) -> CommandResult:
        """Create or replace the worker container.

        Only the worker service is touched (``--no-deps``). Compose recreates the container when its image or its
        configuration changed, and leaves it alone otherwise.
        """
        args = ["up", "-d", "--no-deps"]
        if recreate:
            args.append("--force-recreate")
        if pull_never:
            args += ["--pull", "never"]
        args.append(self._settings.service)
        return self._runner.run(self._compose(*args), timeout_s=self._settings.swap_timeout_s, env=self._tag_env(tag))

    def image_ref(self, tag: str) -> str:
        """The image reference Compose uses for the worker service when the tag is ``tag``."""
        result = self._runner.run(
            self._compose("config", "--images", self._settings.service),
            timeout_s=CONFIG_TIMEOUT_S,
            env=self._tag_env(tag),
        )
        if not result.ok:
            raise DockerError(f"docker compose config failed: {result.tail()}")
        refs = [line.strip() for line in result.stdout.splitlines() if line.strip()]
        if len(refs) != 1:
            raise DockerError(f"expected one image for service {self._settings.service!r}, got {len(refs)}")
        return refs[0]

    def config_hash(self, tag: str) -> str | None:
        """The hash of the configuration that Compose would make the worker container from now, or None if unknown.

        Compose recreates a container when its image or this hash changed. The hash changes with a variable of the
        ``.env`` file, with the compose file and with the image name, also when the image itself is the same. Only the
        hash is read, never the configuration.
        """
        return self.service_hash(self._settings.service, tag)

    def service_hash(self, service: str, tag: str) -> str | None:
        """``config_hash`` for any service of the compose file."""
        result = self._runner.run(
            self._compose("config", "--hash", service), timeout_s=CONFIG_TIMEOUT_S, env=self._tag_env(tag)
        )
        parts = result.stdout.split() if result.ok else []
        return parts[1] if len(parts) == 2 and parts[0] == service else None

    # ------------------------------------------------------------------ Engine

    def container(self) -> ContainerInfo | None:
        """The worker container, or None if it does not exist."""
        result = self._runner.run(
            ["docker", "inspect", "--type", "container", self._settings.container], timeout_s=QUERY_TIMEOUT_S
        )
        if not result.ok:
            if "no such" in result.stderr.lower():
                return None
            raise DockerError(f"docker inspect failed: {result.tail()}")
        try:
            return _container_from_inspect(json.loads(result.stdout)[0])
        except (ValueError, IndexError, TypeError) as exc:
            raise DockerError(f"docker inspect returned unexpected output: {exc}") from exc

    def image_id(self, ref: str) -> str | None:
        """The ID of a local image, or None if there is no such image."""
        result = self._runner.run(["docker", "image", "inspect", "--format", "{{.Id}}", ref], timeout_s=QUERY_TIMEOUT_S)
        if not result.ok:
            if "no such" in result.stderr.lower():
                return None
            raise DockerError(f"docker image inspect failed: {result.tail()}")
        return result.stdout.strip() or None

    def tag(self, source: str, target: str) -> None:
        """Give a local image another name."""
        result = self._runner.run(["docker", "tag", source, target], timeout_s=QUERY_TIMEOUT_S)
        if not result.ok:
            raise DockerError(f"docker tag failed: {result.tail()}")

    def remove_image(self, image_id: str) -> bool:
        """Delete a local image. Best effort: an image that a container still uses stays."""
        result = self._runner.run(["docker", "rmi", image_id], timeout_s=QUERY_TIMEOUT_S)
        if not result.ok:
            logger.info("Image %s was not removed: %s", image_id, result.tail(2))
        return result.ok

    def container_logs(self, lines: int = 40) -> str:
        """The end of the worker container's log, or an empty string if there is none."""
        result = self._runner.run(
            ["docker", "logs", "--tail", str(lines), self._settings.container], timeout_s=QUERY_TIMEOUT_S
        )
        return "\n".join(part for part in (result.stdout.rstrip(), result.stderr.rstrip()) if part)

    def versions(self) -> str:
        """Engine and Compose versions, for the log at start. Never raises."""
        engine = self._runner.run(
            ["docker", "version", "--format", "engine {{.Server.Version}} (API {{.Server.APIVersion}})"],
            timeout_s=QUERY_TIMEOUT_S,
        )
        compose = self._runner.run(["docker", "compose", "version", "--short"], timeout_s=QUERY_TIMEOUT_S)
        engine_text = engine.stdout.strip() if engine.ok else f"engine unavailable ({engine.tail(1)})"
        compose_text = f"compose {compose.stdout.strip()}" if compose.ok else f"compose unavailable ({compose.tail(1)})"
        return f"{engine_text}, {compose_text}"


def self_docker(settings: Settings, runner: Runner) -> Docker:
    """The docker command line, aimed at the service and the container of the manager itself.

    The calls that a deployment makes for the worker service (pull, up, the image name, inspect) then work for the
    manager as well, with the project and the compose file of the manager.
    """
    own = replace(
        settings,
        project_name=settings.self_project_name,
        compose_file=settings.self_compose_file,
        service=settings.self_service,
        container=settings.self_container,
    )
    return Docker(own, runner, all_profiles=True)


# ---------------------------------------------------------------------- A whole compose project (core host)

ONE_OFF_LABEL = "com.docker.compose.oneoff"


@dataclass(frozen=True)
class ProjectContainer:
    """A container of the compose project, with the service it belongs to."""

    service: str
    info: ContainerInfo


@dataclass(frozen=True)
class ServiceDefinition:
    """What a rolling deployment looks at of a service as the compose file defines it."""

    image: str
    container_name: str
    # The Traefik labels.
    labels: dict[str, str]


@dataclass(frozen=True)
class ImageInfo:
    """A local image: what a container of it runs, and its labels."""

    # The layers of the file system and the settings, without labels and dates: the same for two builds of one source.
    runs: str
    labels: frozenset[str]


def read_env_value(path: Path, name: str) -> str | None:
    """The value of ``name`` in a ``.env`` file, or None. The last assignment wins, as it does for Compose.

    A value in double quotes is read as JSON. Anything else is taken as it stands, without surrounding quotes. The file
    is read, never run: a value is data, not a shell command.
    """
    try:
        text = path.read_text(encoding="utf-8")
    except OSError:
        return None
    found: str | None = None
    for line in text.splitlines():
        key, sep, value = line.strip().partition("=")
        if not sep or key.strip() != name:
            continue
        value = value.strip()
        if len(value) >= 2 and value[0] == value[-1] == '"':
            try:
                value = str(json.loads(value))
            except ValueError:
                value = value[1:-1]
        elif len(value) >= 2 and value[0] == value[-1] == "'":
            value = value[1:-1]
        found = value
    return found


class ProjectDocker(Docker):
    """The docker command line, aimed at the whole compose project of a core host.

    The core is many services, not one container: a deployment pulls the images of all of them and lets Compose replace
    the ones that changed. Nothing here removes an image or a container by name, apart from what Compose itself does
    (``--remove-orphans``), the prune of images no container uses, and the old copies of a rolling deployment.
    """

    def pull_project(self, tag: str) -> CommandResult:
        """Download the images of every service of the project for ``tag``."""
        return self._runner.run(self._compose("pull"), timeout_s=self._settings.pull_timeout_s, env=self._tag_env(tag))

    def up_project(self, tag: str, replicas: int) -> CommandResult:
        """Create or replace the services whose image or configuration changed, and remove the ones that are gone."""
        args = ["up", "-d", "--remove-orphans"]
        if self._settings.scale_service:
            args += ["--scale", f"{self._settings.scale_service}={replicas}"]
        return self._runner.run(self._compose(*args), timeout_s=self._settings.swap_timeout_s, env=self._tag_env(tag))

    def replicas(self, service: str | None = None) -> int:
        """Expected number of running copies of a core Compose service."""
        variable = self._settings.replicas_variable
        if service is not None and service != self._settings.scale_service:
            if service != "logos-gateway":
                return 1
            variable = "LOGOS_GATEWAY_REPLICAS"
        raw = read_env_value(self._settings.env_file, variable)
        if raw is None or not raw.strip():
            return 1
        try:
            count = int(raw.strip())
        except ValueError:
            logger.warning("%s is not a whole number; using 1", variable)
            return 1
        if count < 1:
            logger.warning("%s must be at least 1; using 1", variable)
            return 1
        return count

    def services(self) -> list[str]:
        """The services of the project that should run: those of the active profiles."""
        result = self._runner.run(
            self._compose("config", "--services"), timeout_s=CONFIG_TIMEOUT_S, env=self._tag_env(None)
        )
        if not result.ok:
            raise DockerError(f"docker compose config failed: {result.tail()}")
        return [line.strip() for line in result.stdout.splitlines() if line.strip()]

    def project_containers(self) -> list[ProjectContainer]:
        """Every container of the project, stopped ones included. One-off containers (``compose run``) do not count."""
        listing = self._runner.run(
            [
                "docker",
                "ps",
                "-a",
                "-q",
                "--no-trunc",
                "--filter",
                f"label={PROJECT_LABEL}={self._settings.project_name}",
            ],
            timeout_s=QUERY_TIMEOUT_S,
        )
        if not listing.ok:
            raise DockerError(f"docker ps failed: {listing.tail()}")
        ids = [line.strip() for line in listing.stdout.splitlines() if line.strip()]
        if not ids:
            return []
        inspected = self._runner.run(["docker", "inspect", "--type", "container", *ids], timeout_s=QUERY_TIMEOUT_S)
        if not inspected.ok:
            raise DockerError(f"docker inspect failed: {inspected.tail()}")
        try:
            raw_containers = json.loads(inspected.stdout)
            found = []
            for raw in raw_containers:
                labels = (raw.get("Config") or {}).get("Labels") or {}
                if labels.get(ONE_OFF_LABEL) == "True":
                    continue
                found.append(
                    ProjectContainer(service=str(labels.get(SERVICE_LABEL) or ""), info=_container_from_inspect(raw))
                )
        except (ValueError, TypeError, AttributeError) as exc:
            raise DockerError(f"docker inspect returned unexpected output: {exc}") from exc
        return found

    def service_logs(self, services: list[str], lines: int = 30) -> str:
        """The end of the log of some services, or an empty string if there is none."""
        if not services:
            return ""
        result = self._runner.run(
            self._compose("logs", "--no-color", "--tail", str(lines), *services),
            timeout_s=QUERY_TIMEOUT_S,
            env=self._tag_env(None),
        )
        return "\n".join(part for part in (result.stdout.rstrip(), result.stderr.rstrip()) if part)

    def prune_images(self) -> CommandResult:
        """Remove every image that no container uses."""
        return self._runner.run(["docker", "image", "prune", "-af"], timeout_s=self._settings.pull_timeout_s)

    def pull_image(self, reference: str) -> CommandResult:
        """Download one image by name. For an image that is not a service of the project."""
        return self._runner.run(["docker", "pull", reference], timeout_s=self._settings.pull_timeout_s)

    # ------------------------------------------------------------------ Rollback and checks

    def keep_for_rollback(self, containers: list[ProjectContainer]) -> str | None:
        """Tag the image of every container under ``ROLLBACK_TAG`` and return the tag that most of them ran.

        With ``IMAGE_TAG`` set to ``ROLLBACK_TAG``, the compose file that ran before then names exactly these images,
        also when the tag they ran under has moved on since (``latest``). An image of a service that does not use
        ``IMAGE_TAG`` gets the tag too, which changes nothing for it. A container that already runs under
        ``ROLLBACK_TAG`` was started by a rollback. The tag its release ran under is gone from the host, and the tags
        of the services outside ``IMAGE_TAG`` name no release, so the result is then ``None``. Raises ``DockerError``
        if an image cannot be tagged.
        """
        tagged: dict[str, str] = {}
        ran_tags: Counter[str] = Counter()
        started_by_rollback = False
        for container in containers:
            info = container.info
            name, ran_tag = split_image_ref(info.image_ref)
            if not name or not info.image_id:
                continue
            if ran_tag == ROLLBACK_TAG:
                started_by_rollback = True
            elif ran_tag:
                ran_tags[ran_tag] += 1
            if tagged.get(name, info.image_id) != info.image_id:
                logger.warning("Two containers of %s run different images; the rollback keeps the last one", name)
            if tagged.get(name) == info.image_id:
                continue
            result = self._runner.run(
                ["docker", "tag", info.image_id, f"{name}:{ROLLBACK_TAG}"], timeout_s=QUERY_TIMEOUT_S
            )
            if not result.ok:
                raise DockerError(f"the image {info.image_ref} could not be kept for a rollback: {result.tail()}")
            tagged[name] = info.image_id
        if started_by_rollback or not ran_tags:
            return None
        return ran_tags.most_common(1)[0][0]

    def rollback_tag(self, previous_tag: str) -> str:
        """The tag that names the kept images for a rollback: ``previous_tag`` if it still does, else ``ROLLBACK_TAG``.

        With the tag the services ran under, Compose finds the containers that the failed deployment did not replace
        unchanged and leaves them alone, and a later deployment of that tag has nothing to replace. That holds only
        while the tag names the kept images for every service of the compose file in use. A tag that has moved on
        since (``latest``), or any doubt, means ``ROLLBACK_TAG``, under which Compose makes every service anew.
        """
        if not previous_tag or previous_tag == ROLLBACK_TAG:
            return ROLLBACK_TAG
        try:
            kept = self._image_ids(ROLLBACK_TAG)
            if kept and None not in kept.values() and kept == self._image_ids(previous_tag):
                return previous_tag
        except DockerError as exc:
            logger.warning("The rollback uses the tag %s: %s", ROLLBACK_TAG, exc)
        return ROLLBACK_TAG

    def _image_ids(self, tag: str) -> dict[str, str | None]:
        """The local image that each image name of the project stands for with ``tag``."""
        result = self._runner.run(
            self._compose("config", "--images"), timeout_s=CONFIG_TIMEOUT_S, env=self._tag_env(tag)
        )
        if not result.ok:
            raise DockerError(f"docker compose config failed: {result.tail()}")
        refs = dict.fromkeys(line.strip() for line in result.stdout.splitlines() if line.strip())
        return {split_image_ref(ref)[0]: self.image_id(ref) for ref in refs}

    def _configured_services(self, tag: str) -> dict:
        """The services of the compose file as Compose resolves them. The environment in them is never logged."""
        result = self._runner.run(
            self._compose("config", "--format", "json"), timeout_s=CONFIG_TIMEOUT_S, env=self._tag_env(tag)
        )
        if not result.ok:
            raise DockerError(f"docker compose config failed: {result.tail()}")
        try:
            services = json.loads(result.stdout).get("services") or {}
            return dict(services.items())
        except (ValueError, AttributeError) as exc:
            raise DockerError(f"docker compose config returned unexpected output: {exc}") from exc

    def missing_bind_sources(self, tag: str) -> list[str]:
        """The bind mounts of the project whose source Docker would refuse, as ``service: source``.

        Docker creates the missing source of a bind mount, except for one that says ``create_host_path: false``. It
        refuses such a container only when Compose creates it, after Compose has already stopped the old one.
        Each such source is checked with a container that is created from the image of its service and never started,
        so the check sees the host as Docker does. Raises ``DockerError`` if a source cannot be checked.
        """
        services = self._configured_services(tag)
        checked: dict[str, bool] = {}
        missing: list[str] = []
        for service, definition in services.items():
            image = str((definition or {}).get("image") or "")
            for volume in (definition or {}).get("volumes") or []:
                if not isinstance(volume, dict) or volume.get("type") != "bind":
                    continue
                if (volume.get("bind") or {}).get("create_host_path") is not False:
                    continue
                source = str(volume.get("source") or "")
                if not source or not image:
                    continue
                if source not in checked:
                    checked[source] = self._bind_source_exists(source, image)
                if not checked[source]:
                    missing.append(f"{service}: {source}")
        return missing

    def _bind_source_exists(self, source: str, image: str) -> bool:
        name = f"nm-bind-check-{uuid.uuid4().hex[:12]}"
        created = self._runner.run(
            [
                "docker",
                "create",
                "--pull",
                "never",
                "--network",
                "none",
                "--name",
                name,
                "--mount",
                f"type=bind,source={source},target={_BIND_CHECK_TARGET},readonly",
                image,
                # Never run: a command only spares the check an image without one.
                "true",
            ],
            timeout_s=QUERY_TIMEOUT_S,
        )
        if created.ok:
            removed = self._runner.run(["docker", "rm", "-f", name], timeout_s=QUERY_TIMEOUT_S)
            if not removed.ok:
                logger.warning("The container %s of the bind mount check was not removed: %s", name, removed.tail(2))
            return True
        answer = f"{created.stdout}\n{created.stderr}"
        if _BIND_SOURCE_MISSING in answer:
            return False
        if _NO_SUCH_IMAGE.search(answer):
            # The service is not pulled on this host, so Compose does not create it either.
            logger.warning("The bind mount %s was not checked: the image %s is not on the host", source, image)
            return True
        raise DockerError(f"the bind mount {source} could not be checked: {created.tail()}")

    # ------------------------------------------------------------------ Rolling deployment

    def service_definitions(self, tag: str) -> dict[str, ServiceDefinition]:
        """What the compose file says about each service with ``tag``."""
        found = {}
        for service, definition in self._configured_services(tag).items():
            definition = definition or {}
            labels = definition.get("labels") or {}
            found[service] = ServiceDefinition(
                image=str(definition.get("image") or ""),
                container_name=str(definition.get("container_name") or ""),
                # Compose writes ``$`` as ``$$``, so that its output reads as a compose file again.
                labels={
                    str(name): str(value).replace("$$", "$")
                    for name, value in labels.items()
                    if str(name).startswith("traefik.")
                },
            )
        return found

    def inspect_image(self, reference: str) -> ImageInfo | None:
        """What a container of a local image runs, or None if that cannot be read."""
        result = self._runner.run(["docker", "image", "inspect", reference], timeout_s=QUERY_TIMEOUT_S)
        if not result.ok:
            return None
        try:
            image = json.loads(result.stdout)[0]
            config = image.get("Config") or {}
            runs = [image["RootFS"]["Layers"], *(config.get(name) for name in _RUN_SETTINGS)]
            return ImageInfo(runs=json.dumps(runs, sort_keys=True), labels=frozenset(config.get("Labels") or {}))
        except (ValueError, KeyError, IndexError, TypeError, AttributeError):
            return None

    def up_services(
        self,
        tag: str,
        services: list[str],
        *,
        scale: dict[str, int] | None = None,
        deps: bool = True,
        recreate: bool = True,
        remove_orphans: bool = False,
    ) -> CommandResult:
        """``docker compose up`` for some services only.

        Without ``recreate`` the containers there are stay, also when their configuration changed, so that a higher
        ``scale`` starts new ones next to them.
        """
        args = ["up", "-d"]
        if not deps:
            args.append("--no-deps")
        if not recreate:
            args.append("--no-recreate")
        if remove_orphans:
            args.append("--remove-orphans")
        for service, count in (scale or {}).items():
            args += ["--scale", f"{service}={count}"]
        return self._runner.run(
            self._compose(*args, *services), timeout_s=self._settings.swap_timeout_s, env=self._tag_env(tag)
        )

    def exec_in(self, container_id: str, *command: str) -> CommandResult:
        """Run a command inside a running container."""
        return self._runner.run(["docker", "exec", container_id, *command], timeout_s=QUERY_TIMEOUT_S)

    def start_container(self, container_id: str) -> CommandResult:
        return self._runner.run(["docker", "start", container_id], timeout_s=QUERY_TIMEOUT_S)

    def stop_container(self, container_id: str, grace_s: int | None = None) -> CommandResult:
        """Stop a container. It gets ``grace_s`` seconds to end its work, or else its own stop timeout."""
        args = ["docker", "stop"]
        if grace_s is not None:
            args += ["-t", str(grace_s)]
        return self._runner.run([*args, container_id], timeout_s=self._settings.swap_timeout_s)

    def remove_container(self, container_id: str) -> CommandResult:
        """Remove a stopped container."""
        return self._runner.run(["docker", "rm", container_id], timeout_s=QUERY_TIMEOUT_S)


class AgentWorkerDocker(ProjectDocker):
    """Apply the runner and workspace digests of the ordered build to every Compose command, also after a restart."""

    def __init__(self, settings: Settings, runner: Runner) -> None:
        super().__init__(settings, runner)
        self._release_env: dict[str, str] = {}

    def use_release(self, image_env: dict[str, str]) -> None:
        self._release_env = image_env

    def _tag_env(self, tag: str | None) -> dict[str, str]:
        return {**(super()._tag_env(tag) or {}), **self._release_env}

    def resolve_images(self, tag: str) -> dict[str, str]:
        registry = read_env_value(self._settings.env_file, "REGISTRY") or DEFAULT_REGISTRY
        return {
            "REGISTRY": registry,
            "LOGOS_AGENT_IMAGE_SHA256": self._digest(f"{registry}/logos-agent", tag),
            "LOGOS_AGENT_WORKSPACE_IMAGE_SHA256": self._digest(f"{registry}/logos-agent-workspace", tag),
        }

    def _digest(self, repository: str, tag: str) -> str:
        reference = f"{repository}:{tag}"
        result = self.pull_image(reference)
        if not result.ok:
            raise DockerError(f"could not pull {reference}: {result.tail(4)}")
        # Docker reports the distribution manifest digest for the requested tag. A local image can have several
        # RepoDigests (including several indexes pointing at the same platform image).
        match = re.search(r"^Digest: sha256:([a-f0-9]{64})$", result.stdout, re.MULTILINE)
        if match:
            return match.group(1)
        inspected = self._runner.run(
            ["docker", "image", "inspect", "--format", "{{json .RepoDigests}}", reference], timeout_s=QUERY_TIMEOUT_S
        )
        if inspected.ok:
            try:
                refs = json.loads(inspected.stdout)
            except ValueError:
                refs = None
            if isinstance(refs, list):
                prefix = f"{repository}@sha256:"
                digests = {ref[len(prefix) :] for ref in refs if isinstance(ref, str) and ref.startswith(prefix)}
                if len(digests) == 1:
                    digest = digests.pop()
                    if re.fullmatch(r"[a-f0-9]{64}", digest):
                        return digest
        raise DockerError(f"could not determine the manifest digest of {reference}")
