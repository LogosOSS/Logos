"""The command lines of a core host: the whole compose project, its replicas, its containers and its logs."""

from __future__ import annotations

import json
from dataclasses import replace

import pytest
from test_docker_ops import FakeRunner, failed, inspect_json, ok

from logos_node_manager.docker_ops import (
    ONE_OFF_LABEL,
    PROJECT_LABEL,
    ROLLBACK_TAG,
    SERVICE_LABEL,
    ContainerInfo,
    ProjectContainer,
    ProjectDocker,
)
from logos_node_manager.errors import DockerError


def project_with(settings, *results, **changes) -> tuple[ProjectDocker, FakeRunner]:
    runner = FakeRunner(*results)
    return ProjectDocker(replace(settings, **changes), runner), runner


def test_pull_project_pulls_every_service_with_the_tag_in_the_environment(settings):
    docker, runner = project_with(settings, ok())

    assert docker.pull_project("pr-93").ok
    argv, timeout, env = runner.calls[0]
    assert argv[-1] == "pull"
    assert timeout == settings.pull_timeout_s
    assert "pr-93" in env.values()


def test_up_project_scales_the_service_and_removes_orphans(settings):
    docker, runner = project_with(settings, ok())

    docker.up_project("pr-93", 3)

    argv, timeout, _ = runner.calls[0]
    assert argv[-5:] == ("up", "-d", "--remove-orphans", "--scale", "logos-webservice=3")
    assert timeout == settings.swap_timeout_s


def test_up_project_does_not_scale_when_no_service_is_named(settings):
    docker, runner = project_with(settings, ok(), scale_service="")

    docker.up_project("pr-93", 3)

    assert "--scale" not in runner.calls[0][0]


@pytest.mark.parametrize(
    ("text", "expected"),
    [
        (None, 1),
        ("LOGOS_WEBSERVICE_REPLICAS=\n", 1),
        ("LOGOS_WEBSERVICE_REPLICAS=3\n", 3),
        ("LOGOS_WEBSERVICE_REPLICAS=many\n", 1),
        ("LOGOS_WEBSERVICE_REPLICAS=0\n", 1),
    ],
)
def test_replicas_come_from_the_env_file_and_default_to_one(settings, tmp_path, text, expected):
    env_file = tmp_path / ".env"
    if text is not None:
        env_file.write_text(text, encoding="utf-8")
    docker, _ = project_with(settings, env_file=env_file)

    assert docker.replicas() == expected


@pytest.mark.parametrize(
    ("extra", "expected"),
    [("", 1), ("LOGOS_GATEWAY_REPLICAS=2", 2), ("LOGOS_GATEWAY_REPLICAS=", 1)],
)
def test_gateway_and_webservice_replicas_are_independent(settings, tmp_path, extra, expected):
    env_file = tmp_path / ".env"
    env_file.write_text(f"LOGOS_WEBSERVICE_REPLICAS=3\n{extra}\n", encoding="utf-8")
    docker, _ = project_with(settings, env_file=env_file)

    assert docker.replicas("logos-gateway") == expected
    assert docker.replicas("logos-webservice") == 3
    assert docker.replicas("logos-db") == 1


def test_services_are_the_lines_of_compose_config(settings):
    docker, runner = project_with(settings, ok("logos-webservice\n\nlogos-ui\n"))

    assert docker.services() == ["logos-webservice", "logos-ui"]
    assert runner.calls[0][0][-2:] == ("config", "--services")


def test_a_failing_compose_config_is_an_error(settings):
    docker, _ = project_with(settings, failed("no such file"))

    with pytest.raises(DockerError, match="compose config failed"):
        docker.services()


def container(service: str, **labels) -> dict:
    raw = json.loads(inspect_json())[0]
    raw["Config"]["Labels"] = {SERVICE_LABEL: service, **labels}
    return raw


def test_the_containers_of_the_project_skip_one_off_containers(settings):
    inspected = json.dumps([container("logos-webservice"), container("migrate", **{ONE_OFF_LABEL: "True"})])
    docker, runner = project_with(settings, ok("id1\nid2\n"), ok(inspected))

    found = docker.project_containers()

    assert [item.service for item in found] == ["logos-webservice"]
    assert f"label={PROJECT_LABEL}={settings.project_name}" in runner.calls[0][0]


def test_a_project_without_containers_is_not_inspected(settings):
    docker, runner = project_with(settings, ok("\n"))

    assert docker.project_containers() == []
    assert len(runner.calls) == 1


def test_a_failing_listing_is_an_error(settings):
    docker, _ = project_with(settings, failed("daemon down"))

    with pytest.raises(DockerError, match="docker ps failed"):
        docker.project_containers()


def test_a_failing_inspect_is_an_error(settings):
    docker, _ = project_with(settings, ok("id1\n"), failed("gone"))

    with pytest.raises(DockerError, match="docker inspect failed"):
        docker.project_containers()


def test_unexpected_inspect_output_is_an_error(settings):
    docker, _ = project_with(settings, ok("id1\n"), ok(json.dumps(["not a container"])))

    with pytest.raises(DockerError, match="unexpected output"):
        docker.project_containers()


def test_the_log_of_services_combines_both_streams_and_is_empty_without_services(settings):
    docker, runner = project_with(settings, ok("out\n"))

    assert docker.service_logs([]) == ""
    assert runner.calls == []
    assert docker.service_logs(["logos-webservice"], lines=5) == "out"
    assert runner.calls[0][0][-3:] == ("--tail", "5", "logos-webservice")


def test_prune_and_single_pull_use_plain_docker(settings):
    docker, runner = project_with(settings, ok(), ok())

    docker.prune_images()
    docker.pull_image("registry.example/worker:v2")

    assert runner.calls[0][0] == ("docker", "image", "prune", "-af")
    assert runner.calls[1][0] == ("docker", "pull", "registry.example/worker:v2")


# ---------------------------------------------------------------------- Rollback and checks


def ran(service: str, image_ref: str, image_id: str) -> ProjectContainer:
    info = ContainerInfo(
        id=f"{service}-1",
        image_id=image_id,
        image_ref=image_ref,
        status="running",
        running=True,
        restarting=False,
        exit_code=0,
        restart_count=0,
        health=None,
    )
    return ProjectContainer(service, info)


def test_the_images_that_run_are_kept_under_the_rollback_tag(settings):
    docker, runner = project_with(settings, ok(), ok(), ok())
    containers = [
        ran("logos-orchestrator", "registry.example/logos/logos-orchestrator:v1", "sha256:orch"),
        ran("logos-webservice", "registry.example/logos/logos-webservice:v1", "sha256:web"),
        ran("logos-webservice", "registry.example/logos/logos-webservice:v1", "sha256:web"),
        ran("logos-db", "postgres", "sha256:db"),
    ]

    assert docker.keep_for_rollback(containers) == "v1"
    assert [call[0] for call in runner.calls] == [
        ("docker", "tag", "sha256:orch", f"registry.example/logos/logos-orchestrator:{ROLLBACK_TAG}"),
        ("docker", "tag", "sha256:web", f"registry.example/logos/logos-webservice:{ROLLBACK_TAG}"),
        ("docker", "tag", "sha256:db", f"postgres:{ROLLBACK_TAG}"),
    ]


def test_a_project_that_a_rollback_started_names_no_version(settings):
    # The Logos images run under the rollback tag; the proxy and the cache keep tags that name no release.
    docker, runner = project_with(settings, ok(), ok(), ok(), ok())
    containers = [
        ran("logos-orchestrator", f"registry.example/logos/logos-orchestrator:{ROLLBACK_TAG}", "sha256:orch"),
        ran("logos-webservice", f"registry.example/logos/logos-webservice:{ROLLBACK_TAG}", "sha256:web"),
        ran("traefik", "traefik:v3.8.0", "sha256:proxy"),
        ran("valkey", f"valkey/valkey:9.2.1-alpine@sha256:{'a' * 64}", "sha256:cache"),
    ]

    assert docker.keep_for_rollback(containers) is None
    assert [call[0] for call in runner.calls] == [
        ("docker", "tag", "sha256:orch", f"registry.example/logos/logos-orchestrator:{ROLLBACK_TAG}"),
        ("docker", "tag", "sha256:web", f"registry.example/logos/logos-webservice:{ROLLBACK_TAG}"),
        ("docker", "tag", "sha256:proxy", f"traefik:{ROLLBACK_TAG}"),
        ("docker", "tag", "sha256:cache", f"valkey/valkey:{ROLLBACK_TAG}"),
    ]


def test_an_image_that_cannot_be_kept_is_an_error(settings):
    docker, _ = project_with(settings, failed("no space left on device"))

    with pytest.raises(DockerError, match="could not be kept for a rollback: no space left on device"):
        docker.keep_for_rollback([ran("logos-orchestrator", "logos-orchestrator:v1", "sha256:orch")])


def test_a_rollback_uses_the_tag_that_ran_while_it_names_the_kept_images(settings):
    docker, runner = project_with(
        settings,
        ok("logos-orchestrator:node-manager-rollback\nproxy:3\n"),
        ok("sha256:orch\n"),
        ok("sha256:proxy\n"),
        ok("logos-orchestrator:v1\nproxy:3\n"),
        ok("sha256:orch\n"),
        ok("sha256:proxy\n"),
    )

    assert docker.rollback_tag("v1") == "v1"
    argv, _, env = runner.calls[0]
    assert argv[-2:] == ("config", "--images")
    assert env["IMAGE_TAG"] == ROLLBACK_TAG
    assert runner.calls[3][2]["IMAGE_TAG"] == "v1"


@pytest.mark.parametrize(
    "image_of_the_tag",
    [
        # The tag has moved on to another image since.
        ok("sha256:newer\n"),
        # The image of the tag is gone from the host.
        failed("Error response from daemon: No such image: logos-orchestrator:latest"),
    ],
)
def test_a_rollback_uses_the_rollback_tag_when_the_tag_that_ran_names_other_images(settings, image_of_the_tag):
    docker, _ = project_with(
        settings,
        ok("logos-orchestrator:node-manager-rollback\n"),
        ok("sha256:orch\n"),
        ok("logos-orchestrator:latest\n"),
        image_of_the_tag,
    )

    assert docker.rollback_tag("latest") == ROLLBACK_TAG


def test_a_rollback_uses_the_rollback_tag_when_no_tag_ran_or_the_images_cannot_be_named(settings):
    docker, runner = project_with(settings)
    assert docker.rollback_tag("") == ROLLBACK_TAG
    assert not runner.calls

    docker, _ = project_with(settings, failed("invalid compose file"))
    assert docker.rollback_tag("v1") == ROLLBACK_TAG


def config_with(*volumes: dict, image: str = "registry.example/logos/logos-agent:v2") -> str:
    return json.dumps({"services": {"logos-agent": {"image": image, "volumes": list(volumes)}}})


def strict_bind(source: str) -> dict:
    return {"type": "bind", "source": source, "target": "/run/secrets", "bind": {"create_host_path": False}}


def test_only_binds_that_docker_will_not_create_are_checked(settings):
    config = config_with(
        {"type": "bind", "source": "/opt/logos/short", "target": "/s", "bind": {}},
        {"type": "bind", "source": "/opt/logos/long", "target": "/l"},
        {"type": "volume", "source": "data", "target": "/data"},
        strict_bind("/opt/logos/identities"),
    )
    docker, runner = project_with(settings, ok(config), ok(), ok())

    assert docker.missing_bind_sources("v2") == []
    config_call, create, remove = runner.calls
    assert config_call[0][-3:] == ("config", "--format", "json")
    assert "v2" in config_call[2].values()
    argv = create[0]
    assert argv[:4] == ("docker", "create", "--pull", "never")
    assert "type=bind,source=/opt/logos/identities,target=/node-manager-bind-check,readonly" in argv
    assert argv[-2:] == ("registry.example/logos/logos-agent:v2", "true")
    name = argv[argv.index("--name") + 1]
    assert remove[0] == ("docker", "rm", "-f", name)


def test_a_bind_source_that_docker_refuses_is_reported(settings):
    refused = failed(
        'Error response from daemon: invalid mount config for type "bind": '
        "bind source path does not exist: /opt/logos/identities"
    )
    docker, runner = project_with(settings, ok(config_with(strict_bind("/opt/logos/identities"))), refused)

    assert docker.missing_bind_sources("v2") == ["logos-agent: /opt/logos/identities"]
    assert len(runner.calls) == 2


def test_a_bind_source_is_checked_once_for_every_service(settings):
    config = json.dumps(
        {
            "services": {
                "a": {"image": "a:v2", "volumes": [strict_bind("/opt/x")]},
                "b": {"image": "b:v2", "volumes": [strict_bind("/opt/x")]},
            }
        }
    )
    docker, runner = project_with(settings, ok(config), failed("bind source path does not exist: /opt/x"))

    assert docker.missing_bind_sources("v2") == ["a: /opt/x", "b: /opt/x"]
    assert len(runner.calls) == 2


def test_a_bind_of_an_image_that_is_not_on_the_host_is_not_held_against_the_deployment(settings):
    docker, _ = project_with(
        settings, ok(config_with(strict_bind("/opt/x"))), failed("Error: No such image: logos-agent:v2")
    )

    assert docker.missing_bind_sources("v2") == []


def test_a_bind_check_that_fails_otherwise_is_an_error(settings):
    docker, _ = project_with(settings, ok(config_with(strict_bind("/opt/x"))), failed("permission denied"))

    with pytest.raises(DockerError, match="could not be checked: permission denied"):
        docker.missing_bind_sources("v2")


@pytest.mark.parametrize("answer", [failed("variable is not set"), ok("not json")])
def test_a_config_that_cannot_be_read_is_an_error(settings, answer):
    docker, _ = project_with(settings, answer)

    with pytest.raises(DockerError):
        docker.missing_bind_sources("v2")


def test_up_services_can_start_copies_next_to_the_running_ones(settings):
    docker, runner = project_with(settings, ok(), ok())

    docker.up_services("v2", ["logos-gateway"], scale={"logos-gateway": 2}, recreate=False)
    docker.up_services("v2", ["logos-db"], deps=False)

    assert runner.calls[0][0][-6:] == ("up", "-d", "--no-recreate", "--scale", "logos-gateway=2", "logos-gateway")
    assert runner.calls[1][0][-4:] == ("up", "-d", "--no-deps", "logos-db")


def test_two_builds_of_one_source_run_the_same(settings):
    def image(layer: str, revision: str) -> str:
        config = {"Env": ["PATH=/usr/bin"], "Labels": {"org.opencontainers.image.revision": revision}}
        return json.dumps([{"Created": revision, "Config": config, "RootFS": {"Layers": [layer]}}])

    docker, _ = project_with(settings, ok(image("a", "1")), ok(image("a", "2")), ok(image("b", "2")))

    first, rebuilt, changed = (docker.inspect_image("x") for _ in range(3))

    assert first.runs == rebuilt.runs
    assert first.runs != changed.runs


def test_the_traefik_labels_of_a_service_read_as_a_container_carries_them(settings):
    rule = {"traefik.http.routers.x.rule": "PathRegexp(`^/v1$$`)", "other": "label"}
    definition = {"image": "registry/logos-gateway:v2", "labels": rule}
    docker, _ = project_with(settings, ok(json.dumps({"services": {"logos-gateway": definition}})))

    found = docker.service_definitions("v2")["logos-gateway"]

    assert found.labels == {"traefik.http.routers.x.rule": "PathRegexp(`^/v1$`)"}
    assert (found.image, found.container_name) == ("registry/logos-gateway:v2", "")
