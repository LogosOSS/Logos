"""Deployment on the dedicated engine, including a fresh installation and restart during an order."""

import json
from dataclasses import replace
from pathlib import Path
from unittest.mock import Mock

import pytest
from conftest import FakeEngine, queued
from test_core_target import FakeProject, container
from test_docker_ops import FakeRunner, failed, ok

from logos_node_manager.agent_worker_target import MODEL_RELAYS, WORKER_SERVICES, WORKSPACE, AgentWorkerTarget
from logos_node_manager.compose_source import ComposeSource
from logos_node_manager.config import AGENT_WORKER, Settings
from logos_node_manager.deployer import Deployer
from logos_node_manager.docker_ops import AgentWorkerDocker, ProjectContainer, self_docker
from logos_node_manager.errors import ComposeError, DockerError
from logos_node_manager.self_update import SelfUpdater, SelfUpdateStore
from logos_node_manager.state import Outcome, Phase, StateStore

REGISTRY = "registry.example:5000/logos"
RUNNER_DIGEST = "a" * 64
WORKSPACE_DIGEST = "b" * 64
RELAY_DIGEST = "c" * 64
RELAY_IMAGE = f"{REGISTRY}/logos-agent-model-relay@sha256:{RELAY_DIGEST}"
WORKER_BUNDLE = Path(__file__).resolve().parents[2] / "logos-agent" / "compose.worker.yaml"
LEGACY_ENV = {
    "REGISTRY": REGISTRY,
    "LOGOS_AGENT_IMAGE_SHA256": RUNNER_DIGEST,
    "LOGOS_AGENT_WORKSPACE_IMAGE_SHA256": WORKSPACE_DIGEST,
}

IMAGE_ENV = {**LEGACY_ENV, "LOGOS_AGENT_MODEL_RELAY_IMAGE": RELAY_IMAGE}


@pytest.fixture
def agent_settings(tmp_path):
    settings = Settings.from_env(
        {
            "NODE_MANAGER_KIND": AGENT_WORKER,
            "NODE_MANAGER_PROJECT_DIR": str(tmp_path),
            "NODE_MANAGER_DEPLOYER_KEY": "agent-deployer",
            "NODE_MANAGER_NODE_KEY": "gpu",
            "NODE_MANAGER_DRAIN_ENABLED": "true",
            "NODE_MANAGER_LOGOS_URL": "https://logos.example",
            "NODE_MANAGER_STABILITY_WINDOW_S": "0",
            "NODE_MANAGER_CORE_VERIFY_TIMEOUT_S": "10",
        }
    )
    settings.env_file.write_text(f"REGISTRY={REGISTRY}\n")
    return settings


def test_a_separate_manager_project_and_credential_adopt_the_existing_worker_project(agent_settings):
    s = agent_settings
    assert s.project_name == "logos-agent-worker"
    assert s.self_service == s.self_project_name == s.self_container == "logos-agent-worker-deployer"
    assert s.self_compose_file == s.project_dir / "docker-compose.deployer.yml"
    assert s.logos_enabled and s.deployer_key == "agent-deployer"
    assert not (s.node_key or s.drain_enabled or s.scale_service or s.core_health_url)


def test_application_and_self_update_require_their_own_versioned_bundles(agent_settings, store):
    engine = FakeEngine()
    source = ComposeSource(agent_settings, engine, store.compose_dir)
    record = queued(store, "v2")
    assert source.enabled()
    assert source.fetch(record).path.name == "agent-worker.yaml"
    assert source.fetch(record, own=True).path.name == "agent-worker-deployer.yml"
    for own in (False, True):
        engine.copy_error = "Could not find the file in the container"
        with pytest.raises(ComposeError, match="could not be copied"):
            source.fetch(record, own=own)
        engine.copy_error = None
    engine.labels = {}
    with pytest.raises(ComposeError, match="dedicated agent-worker compose bundle"):
        source.fetch(record, own=True)


def test_agent_self_updates_follow_success_by_default(agent_settings, store):
    runner = FakeRunner()
    updates = SelfUpdateStore(agent_settings.state_dir)
    updater = SelfUpdater(agent_settings, self_docker(agent_settings, runner), updates, runner)
    order = queued(store, "v2")
    order.phase = Phase.DONE
    order.outcome = Outcome.SUCCEEDED
    updater.after_deployment(order)
    assert updates.load(order.id).tag == order.tag
    agent_settings.env_file.write_text("NODE_MANAGER_SELF_UPDATE=false\n")
    assert not updater.enabled()


@pytest.mark.parametrize("standalone", [False, True])
def test_release_images_are_pinned_and_restored_before_compose_on_restart(agent_settings, store, standalone):
    engine = FakeEngine()
    if standalone:
        engine.content = WORKER_BUNDLE.read_text()
    expected_env = IMAGE_ENV if standalone else LEGACY_ENV
    source = ComposeSource(agent_settings, engine, store.compose_dir)
    # First pull reports its manifest directly; the second engine reports the selected repository among other aliases.
    runner = FakeRunner(
        ok(f"Digest: sha256:{RUNNER_DIGEST}\n"),
        ok(),
        ok(
            json.dumps(
                [f"other/repo@sha256:{RUNNER_DIGEST}", f"{REGISTRY}/logos-agent-workspace@sha256:{WORKSPACE_DIGEST}"]
            )
        ),
        *([ok(f"Digest: sha256:{RELAY_DIGEST}\n")] if standalone else []),
        ok(),
    )
    docker = AgentWorkerDocker(agent_settings, runner)
    d = Deployer(agent_settings, docker, store, compose=source, target_factory=lambda d: AgentWorkerTarget(d, docker))
    d._prepare(queued(store, "release"))
    saved = store.load("run-1")
    assert saved.agent_image_env == expected_env and saved.compose_settled
    assert runner.calls[0][0] == ("docker", "pull", f"{REGISTRY}/logos-agent:release")
    assert runner.calls[1][0] == ("docker", "pull", f"{REGISTRY}/logos-agent-workspace:release")
    if standalone:
        assert runner.calls[3][0] == ("docker", "pull", f"{REGISTRY}/logos-agent-model-relay:release")
    assert runner.calls[-1][2] == {"IMAGE_TAG": "release", **expected_env}

    agent_settings.env_file.write_text("REGISTRY=moved.example/other\n")
    resumed_runner = FakeRunner(ok("agent-worker\n"), ok())
    resumed = AgentWorkerDocker(agent_settings, resumed_runner)
    d = Deployer(agent_settings, resumed, store, compose=source, target_factory=lambda d: AgentWorkerTarget(d, resumed))
    saved.phase = Phase.VERIFYING
    d._prepare(saved)
    assert resumed.services() == ["agent-worker"]
    resumed.service_logs(["agent-worker"])
    assert all(env == expected_env and saved.compose_file in argv for argv, _, env in resumed_runner.calls)


@pytest.mark.parametrize(
    "results", [(failed("pull declined"),), (ok(), ok("[]")), (ok(), ok('["other/repo@sha256:abc"]'))]
)
def test_an_unavailable_digest_prevents_deployment(agent_settings, results):
    docker = AgentWorkerDocker(agent_settings, FakeRunner(*results))
    with pytest.raises(DockerError, match="could not"):
        docker.resolve_images("build", WORKER_BUNDLE, {})


def test_missing_relay_manifest_fails_before_applying_the_bundle(agent_settings, store):
    engine = FakeEngine()
    engine.content = WORKER_BUNDLE.read_text()
    source = ComposeSource(agent_settings, engine, store.compose_dir)
    runner = FakeRunner(failed("manifest unavailable"))
    docker = AgentWorkerDocker(agent_settings, runner)
    deployer = Deployer(
        agent_settings, docker, store, compose=source, target_factory=lambda d: AgentWorkerTarget(d, docker)
    )
    record = queued(store, "v2")
    record.agent_image_env = LEGACY_ENV  # Interrupted after the two shared images were pinned.
    deployer._prepare(record)
    assert record.outcome is Outcome.FAILED
    assert "logos-agent-model-relay:v2" in record.message
    assert [argv for argv, _, _ in runner.calls] == [("docker", "pull", f"{REGISTRY}/logos-agent-model-relay:v2")]


def healthy_worker(relay_image=RELAY_IMAGE):
    runner = f"{REGISTRY}/logos-agent@sha256:{RUNNER_DIGEST}"
    workspace = f"{REGISTRY}/logos-agent-workspace@sha256:{WORKSPACE_DIGEST}"
    items = [
        ProjectContainer(
            name, container(name, health="healthy", image_ref=relay_image if name in MODEL_RELAYS else runner)
        )
        for name in sorted(WORKER_SERVICES)
    ]
    items.append(ProjectContainer(WORKSPACE, container("init", image_ref=workspace, running=False, status="exited")))
    return items


@pytest.mark.parametrize("standalone", [False, True])
def test_heartbeat_and_recovery_may_take_longer_than_the_initial_health_retries(agent_settings, clock, standalone):
    project = FakeProject()
    project.containers = []
    project.service_names = sorted(WORKER_SERVICES | {WORKSPACE})
    healthy = healthy_worker(RELAY_IMAGE if standalone else f"{REGISTRY}/logos-agent@sha256:{RUNNER_DIGEST}")
    warming = [
        (
            ProjectContainer(c.service, replace(c.info, health="unhealthy", restart_count=1))
            if c.service == "agent-worker"
            else c
        )
        for c in healthy
    ]
    project.on_up = lambda: project.timeline.extend([warming, warming, healthy, healthy])
    store = StateStore(agent_settings.state_dir)
    d = Deployer(
        agent_settings,
        None,
        store,
        target_factory=lambda d: AgentWorkerTarget(d, project),
        clock=clock,
        sleep=clock.sleep,
    )
    record = queued(store, "release")
    record.agent_image_env = IMAGE_ENV if standalone else LEGACY_ENV
    assert d.process(record).outcome is Outcome.SUCCEEDED
    assert any("agent-worker" in event["note"] and "waiting" in event["note"] for event in record.events)
    assert [call[0] for call in project.calls] == ["pull_project", "missing_bind_sources", "up_project"]


def test_a_partial_start_is_retried_with_the_requested_build(agent_settings, clock):
    project = FakeProject()
    project.up_project = Mock(side_effect=[failed("dependency is unhealthy"), ok()])
    store = StateStore(agent_settings.state_dir)
    d = Deployer(
        agent_settings,
        None,
        store,
        target_factory=lambda d: AgentWorkerTarget(d, project),
        clock=clock,
        sleep=clock.sleep,
    )
    record = queued(store, "release")
    d.target.swap(record)
    assert record.phase is Phase.VERIFYING
    assert [call.args for call in project.up_project.call_args_list] == [("release", 1), ("release", 1)]


@pytest.mark.parametrize(
    "service,change",
    [
        ("agent-worker", {"image_ref": "old:runner"}),
        ("logos-agent-gateway", {"health": None}),
        ("logos-agent-egress-proxy", {"image_ref": RELAY_IMAGE}),
        ("logos-agent-remote-gateway", {"image_ref": f"{REGISTRY}/logos-agent@sha256:{RUNNER_DIGEST}"}),
        (WORKSPACE, {"exit_code": 2}),
        (WORKSPACE, {"status": "running", "running": True}),
        (WORKSPACE, {"image_ref": "old:workspace"}),
    ],
)
def test_all_relays_and_the_completed_workspace_job_must_match_the_release(agent_settings, clock, service, change):
    project = FakeProject()
    project.service_names = sorted(WORKER_SERVICES | {WORKSPACE})
    project.containers = [
        ProjectContainer(c.service, replace(c.info, **change) if c.service == service else c.info)
        for c in healthy_worker()
    ]
    store = StateStore(agent_settings.state_dir)
    d = Deployer(
        agent_settings,
        None,
        store,
        target_factory=lambda d: AgentWorkerTarget(d, project),
        clock=clock,
        sleep=clock.sleep,
    )
    record = queued(store, "release")
    record.phase = Phase.VERIFYING
    record.agent_image_env = IMAGE_ENV
    assert d.process(record).outcome is Outcome.FAILED
    assert service in record.message
    assert ("service_logs", (service,)) in project.calls


def test_a_failed_agent_worker_keeps_no_images_and_does_not_roll_back(agent_settings, clock):
    # The worker pins its images by digest, so a rollback under the local tag would start the failed build again.
    project = FakeProject()
    project.up_error = "port is already allocated"
    store = StateStore(agent_settings.state_dir)
    d = Deployer(
        agent_settings,
        None,
        store,
        target_factory=lambda d: AgentWorkerTarget(d, project),
        clock=clock,
        sleep=clock.sleep,
    )
    record = queued(store, "release")
    record.agent_image_env = IMAGE_ENV

    record = d.process(record)

    assert record.outcome is Outcome.FAILED
    assert not record.rollback_images_kept
    assert not [call for call in project.calls if call[0] == "keep_for_rollback"]
    assert len([call for call in project.calls if call[0] == "up_project"]) >= 1
    assert all(call[1] == "release" for call in project.calls if call[0] == "up_project")
