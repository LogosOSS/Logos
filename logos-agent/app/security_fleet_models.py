"""Validated contracts of the fleet inventory snapshot and of the fleet assessment artifact."""

from __future__ import annotations

import functools
import ipaddress
import re
from datetime import datetime, timedelta, timezone
from typing import Annotated, Literal

from pydantic import BaseModel, ConfigDict, Field, StringConstraints, field_validator, model_validator

HOSTNAME = re.compile(r"^(?=.{1,253}$)[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$")
IMAGE_ID = r"^sha256:[a-f0-9]{64}$"
MAX_HOSTS = 2000
MAX_CONTAINERS = 300
MAX_PACKAGES = 300
MAX_IMAGES = 5000
MAX_GROUPS = 8
MAX_PORTS = 100
MAX_NETWORKS = 20
MAX_FIREWALL_RULES = 200


class Strict(BaseModel):
    model_config = ConfigDict(extra="forbid")


class FleetOs(Strict):
    id: str | None = Field(default=None, max_length=64)
    version_id: str | None = Field(default=None, max_length=64)
    arch: str | None = Field(default=None, max_length=32)
    pretty_name: str | None = Field(default=None, max_length=200)


class FleetDocker(Strict):
    version: str | None = Field(default=None, max_length=64)
    state: str | None = Field(default=None, max_length=64)


class FleetPort(Strict):
    """One published port binding: `host_ip` None means every host interface."""

    container_port: int = Field(ge=1, le=65535)
    protocol: Literal["tcp", "udp", "sctp"] = "tcp"
    host_ip: str | None = None
    host_port: int = Field(ge=1, le=65535)

    @field_validator("host_ip")
    @classmethod
    def address(cls, value: str | None) -> str | None:
        if value is None or value == "":
            return None
        return str(ipaddress.ip_address(value))


def _port_order(port: FleetPort) -> tuple:
    return (port.host_port, port.protocol, port.container_port, port.host_ip or "")


class FleetContainer(Strict):
    """A running container. `published_ports` and `networks` are None when the source did not report them."""

    name: str = Field(min_length=1, max_length=200)
    image_ref: str | None = Field(default=None, max_length=500)
    image_id: str = Field(pattern=IMAGE_ID)
    repo_digests: list[str] = Field(default_factory=list, max_length=20)
    compose_project: str | None = Field(default=None, max_length=200)
    compose_service: str | None = Field(default=None, max_length=200)
    published_ports: list[FleetPort] | None = Field(default=None, max_length=MAX_PORTS)
    networks: list[str] | None = Field(default=None, max_length=MAX_NETWORKS)

    @field_validator("repo_digests")
    @classmethod
    def short_digests(cls, value: list[str]) -> list[str]:
        if any(len(item) > 500 for item in value):
            raise ValueError("repo_digests entries are limited to 500 characters")
        return value

    @field_validator("published_ports")
    @classmethod
    def sorted_ports(cls, value: list[FleetPort] | None) -> list[FleetPort] | None:
        if value is None:
            return None
        return sorted({_port_order(p): p for p in value}.values(), key=_port_order)

    @field_validator("networks")
    @classmethod
    def sorted_networks(cls, value: list[str] | None) -> list[str] | None:
        if value is None:
            return None
        if any(not item or len(item) > 200 for item in value):
            raise ValueError("Network names must be 1 to 200 characters")
        return sorted(set(value))


class FleetFirewallRule(Strict):
    """One rule: `port` is a port or `low:high` range, None for every port; `source` and `destination`
    are `any` or a CIDR.

    `direction` "in" is an inbound rule for the host's own services; "route" a rule for traffic the
    host forwards, which with Docker is traffic to published container ports. A route rule's
    `destination` is the container address it is limited to, if any.
    """

    direction: Literal["in", "route"] = "in"
    action: Literal["allow", "deny", "reject", "limit"]
    protocol: Literal["tcp", "udp", "any"] = "any"
    port: str | None = Field(default=None, pattern=r"^[0-9]{1,5}(:[0-9]{1,5})?$")
    source: str = "any"
    destination: str = "any"

    @field_validator("port")
    @classmethod
    def port_range(cls, value: str | None) -> str | None:
        if value is None:
            return None
        bounds = [int(part) for part in value.split(":")]
        if not all(1 <= bound <= 65535 for bound in bounds) or bounds != sorted(bounds):
            raise ValueError("Ports must be 1 to 65535, a range low:high")
        return value

    @field_validator("source", "destination")
    @classmethod
    def network(cls, value: str) -> str:
        if value == "any":
            return value
        return str(ipaddress.ip_network(value, strict=False))


class FleetFirewall(Strict):
    """The host's firewall as it is live, inbound and route rules in one list, in rule order.

    `filters_published_ports` says whether the firewall filters ports that containers publish
    (with Docker: rules in its DOCKER-USER chain); None when the source cannot tell.
    `default_routed` is what happens to published-port traffic no route rule matched. `rules` is
    None when the source did not report them, and an empty list when the host has none.
    """

    active: bool
    default_incoming: Literal["allow", "deny", "reject"] | None = None
    filters_published_ports: bool | None = None
    default_routed: Literal["allow", "deny", "reject"] | None = None
    rules: list[FleetFirewallRule] | None = Field(default=None, max_length=MAX_FIREWALL_RULES)


def normalise_host_key(value: str) -> str:
    """Canonical host key shared by inventory and scan intake."""
    value = value.strip().lower()
    if not HOSTNAME.match(value):
        raise ValueError("Host key must be a hostname")
    return value


class FleetHost(Strict):
    key: str
    kind: Literal["vm", "physical"]
    display_name: str = Field(min_length=1, max_length=200)
    groups: dict[str, str] = Field(default_factory=dict)
    inventory_ref: str | None = Field(default=None, max_length=200)
    coverage: Literal["ok", "stale", "failed", "not_covered"] = "not_covered"
    coverage_reason: str | None = Field(default=None, max_length=200)
    os: FleetOs | None = None
    kernel: str | None = Field(default=None, max_length=200)
    packages: dict[str, str] = Field(default_factory=dict)
    docker: FleetDocker | None = None
    firewall: FleetFirewall | None = None
    containers: list[FleetContainer] = Field(default_factory=list, max_length=MAX_CONTAINERS)

    @field_validator("key")
    @classmethod
    def host_key(cls, value: str) -> str:
        return normalise_host_key(value)

    @field_validator("groups")
    @classmethod
    def bounded_groups(cls, value: dict[str, str]) -> dict[str, str]:
        if len(value) > MAX_GROUPS:
            raise ValueError(f"At most {MAX_GROUPS} groups")
        if any(not k or len(k) > 64 or len(v) > 200 for k, v in value.items()):
            raise ValueError("Group names are limited to 64 and values to 200 characters")
        return value

    @field_validator("packages")
    @classmethod
    def bounded_packages(cls, value: dict[str, str]) -> dict[str, str]:
        if len(value) > MAX_PACKAGES:
            raise ValueError(f"At most {MAX_PACKAGES} packages")
        if any(not k or len(k) > 200 or len(v) > 200 for k, v in value.items()):
            raise ValueError("Package names and versions are limited to 200 characters")
        return value

    @model_validator(mode="after")
    def unique_containers(self) -> "FleetHost":
        names = [container.name for container in self.containers]
        if len(set(names)) != len(names):
            raise ValueError("Container names must be unique per host")
        return self


class FleetImage(Strict):
    image_id: str = Field(pattern=IMAGE_ID)
    repositories: list[str] = Field(default_factory=list, max_length=20)
    scan: Literal["scanned", "gap"]
    gap_reason: str | None = Field(default=None, max_length=200)
    scanned_at: datetime | None = None

    @field_validator("repositories")
    @classmethod
    def short_repositories(cls, value: list[str]) -> list[str]:
        if any(len(item) > 500 for item in value):
            raise ValueError("repositories entries are limited to 500 characters")
        return value


class InventoryInput(Strict):
    source: str = Field(min_length=1, max_length=100, pattern=r"^[A-Za-z0-9][A-Za-z0-9._-]*$")
    observed_at: datetime
    complete: bool
    hosts: list[FleetHost] = Field(max_length=MAX_HOSTS)
    images: list[FleetImage] = Field(default_factory=list, max_length=MAX_IMAGES)

    @field_validator("observed_at")
    @classmethod
    def aware_and_not_future(cls, value: datetime) -> datetime:
        if value.tzinfo is None or value.utcoffset() is None:
            raise ValueError("observed_at needs a timezone")
        if value > datetime.now(timezone.utc) + timedelta(minutes=5):
            raise ValueError("observed_at lies in the future")
        return value

    @model_validator(mode="after")
    def unique_keys(self) -> "InventoryInput":
        keys = [host.key for host in self.hosts]
        if len(set(keys)) != len(keys):
            raise ValueError("Host keys must be unique in a request")
        ids = [image.image_id for image in self.images]
        if len(set(ids)) != len(ids):
            raise ValueError("Image IDs must be unique in a request")
        return self


# --- fleet assessment artifact ---------------------------------------------------

MAX_BATCH = 25
MAX_QUESTIONS = 20


class FleetQuestion(Strict):
    """A fact the evidence lacks that would disarm the finding, and the hosts it concerns."""

    question: str = Field(min_length=20, max_length=2000)
    hosts: list[str] = Field(min_length=1, max_length=MAX_HOSTS)


class FleetItem(Strict):
    """The model's rating of one assessment pair of its batch."""

    assessment_id: int
    rating: Literal["urgent", "unconfirmed", "relevant", "low", "not_relevant"]
    rationale: str = Field(min_length=40, max_length=8000)
    recommended_action: str = Field(min_length=20, max_length=6000)
    affected_hosts: list[str] = Field(max_length=MAX_HOSTS)
    questions: list[FleetQuestion] = Field(default_factory=list, max_length=MAX_QUESTIONS)
    commit_sha: str | None = Field(default=None, pattern=r"^[0-9a-f]{40,64}$")

    @model_validator(mode="after")
    def questions_only_when_unconfirmed(self) -> "FleetItem":
        if self.rating == "unconfirmed" and not self.questions:
            raise ValueError("An unconfirmed rating must ask at least one question")
        if self.rating != "unconfirmed" and self.questions:
            raise ValueError("Only an unconfirmed rating asks questions")
        return self


class FleetReport(Strict):
    """The artifact `/artifacts/fleet-assessment.json` of a fleet assessment session."""

    items: list[FleetItem] = Field(min_length=1, max_length=MAX_BATCH)


class AnswerInput(Strict):
    """An admin's answer to one of the questions of an `unconfirmed` rating."""

    question: Annotated[str, StringConstraints(strip_whitespace=True, min_length=20, max_length=2000)]
    answer: Annotated[str, StringConstraints(strip_whitespace=True, min_length=20, max_length=2000)]


class OverrideInput(Strict):
    """An admin's rating of a pair, held until its evidence changes."""

    rating: Literal["urgent", "unconfirmed", "relevant", "low", "not_relevant"]
    reason: Annotated[str, StringConstraints(strip_whitespace=True, min_length=20, max_length=2000)]


@functools.lru_cache(maxsize=4096)
def image_repository(ref: str | None) -> str | None:
    """The repository of an image reference, without tag or digest, with Docker Hub's implicit parts.

    `postgres:17`, `library/postgres` and `docker.io/library/postgres@sha256:…` all give
    `docker.io/library/postgres`.
    """
    if not ref:
        return None
    name = ref.strip().lower().split("@", 1)[0]
    head, _, last = name.rpartition("/")
    if ":" in last:
        last = last.split(":", 1)[0]
    parts = [*head.split("/"), last] if head else [last]
    if len(parts) == 1:
        parts = ["docker.io", "library", *parts]
    elif not ("." in parts[0] or ":" in parts[0] or parts[0] == "localhost"):
        parts = ["docker.io", *parts]
    if parts[0] in ("index.docker.io", "registry-1.docker.io"):
        parts[0] = "docker.io"
    if parts[0] == "docker.io" and len(parts) == 2:
        parts.insert(1, "library")
    return "/".join(parts) or None


# A registry host (with an optional port) and at least one path component, as `image_repository` gives it.
REPOSITORY = re.compile(r"^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]+)?(/[a-z0-9]+([._-]+[a-z0-9]+)*)+$")


Scope = Annotated[str | None, StringConstraints(strip_whitespace=True, max_length=200)]


class NoteInput(Strict):
    """A standing fact about part of the fleet. It applies where every scope field it sets matches.

    Host and group scope a host; compose project, compose service and image scope its containers.
    """

    host: Scope = None
    group_name: Scope = None
    group_value: Scope = None
    compose_project: Scope = None
    compose_service: Scope = None
    image: Annotated[str | None, StringConstraints(strip_whitespace=True, max_length=500)] = None
    fact: Annotated[str, StringConstraints(strip_whitespace=True, min_length=20, max_length=2000)]

    @model_validator(mode="before")
    @classmethod
    def blank_is_unset(cls, value):
        if isinstance(value, dict):
            return {k: (None if isinstance(v, str) and not v.strip() and k != "fact" else v) for k, v in value.items()}
        return value

    @model_validator(mode="after")
    def coherent_scope(self) -> "NoteInput":
        if self.host is not None:
            self.host = normalise_host_key(self.host)
        if self.image is not None:
            if self.image.lower().startswith("sha256:"):
                raise ValueError("Image must be a repository such as docker.io/library/postgres, not an image ID")
            self.image = image_repository(self.image)
            if not self.image or not REPOSITORY.match(self.image):
                raise ValueError("Image must be a repository such as docker.io/library/postgres")
        if not any((self.host, self.group_name, self.compose_project, self.image)):
            raise ValueError("Set a host, a group, a compose project or an image")
        if (self.group_name is None) != (self.group_value is None):
            raise ValueError("A group needs both its name and its value")
        if self.compose_service is not None and self.compose_project is None:
            raise ValueError("A compose service needs its compose project")
        return self
