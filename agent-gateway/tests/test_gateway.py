"""Opt-in test of the shipped nginx image, never a running Logos deployment.

RUN_AGENT_GATEWAY_TESTS=1 python -m pytest agent-gateway/tests
"""

import json
import os
import re
import subprocess
import time
import uuid
from pathlib import Path
from urllib.error import HTTPError, URLError
from urllib.request import Request, urlopen

import pytest

pytestmark = pytest.mark.skipif(os.getenv("RUN_AGENT_GATEWAY_TESTS") != "1", reason="Opt-in disposable Docker test")


def docker(*args):
    return subprocess.check_output(["docker", *args], text=True).strip()


SECRET = "test-internal-secret"
# Every character with a meaning in an nginx configuration or a shell.
HOSTILE_SECRET = 'a")(b!c]#d\\"(e@\\f[g.h!i^j[k\'l`m$n${o};p{q}r s'


def authorizations(upstream):
    """The Authorization headers the credential issuer received, in order."""
    return docker("exec", upstream, "cat", "/tmp/authorization.log").splitlines()


UPSTREAM_CONFIG = """log_format authorization escape=none '$http_authorization';
    server {
        listen 8080;
        location = /internal/agent_credentials {
            access_log /tmp/authorization.log authorization;
            if (-f /tmp/revoked) { return 403; }
            add_header X-Logos-Agent-Token "test-short-lived-token" always;
            return 204;
        }
        location / { return 503; }
    }
    server {
        listen 8081;
        location /v1/ {
            default_type application/json;
            add_header X-Logos-Agent-Relay-Secret "not visible to callers";
            add_header X-Logos-Agent-Inference "not visible to callers";
            add_header X-Test-Received-Agent-Secret "$http_x_logos_agent_relay_secret";
            add_header Authorization "not visible to callers";
            return 200 '{"path":"$uri","authorization":"$http_authorization",
                         "tag":"$http_x_logos_client_tag",
                         "mode":"$http_x_logos_agent_inference",
                         "alternative":"$http_logos_key", "anthropic":"$http_x_api_key",
                         "anthropic_version":"$http_anthropic_version","anthropic_beta":"$http_anthropic_beta"}';
        }
    }"""


def run_upstream(identity, upstream, config):
    """The credential issuer and the inference gateway, under the names the gateway proxies to."""
    docker(
        "run",
        "-d",
        "--name",
        upstream,
        "--network",
        identity,
        "--network-alias",
        "logos-orchestrator",
        "--network-alias",
        "logos-gateway",
        "-v",
        f"{config}:/etc/nginx/conf.d/default.conf:ro",
        "--entrypoint",
        "nginx",
        identity,
        "-g",
        "daemon off;",
    )


def wait_healthy(base, proxy):
    for _ in range(100):
        try:
            with urlopen(base + "/healthz", timeout=1):
                return
        except (URLError, TimeoutError):
            time.sleep(0.1)
    pytest.fail("Gateway did not become healthy: " + docker("logs", proxy))


@pytest.fixture
def gateway(tmp_path, request):
    config_override = getattr(request, "param", SECRET)
    secret, mode, upstream_late = (
        (config_override + (False,))[:3] if isinstance(config_override, tuple) else (config_override, "local", False)
    )
    root = Path(__file__).resolve().parents[2]
    identity = "agent-gateway-test-" + uuid.uuid4().hex[:12]
    upstream, proxy = identity + "-upstream", identity + "-proxy"
    config = tmp_path / "upstream.conf"
    config.write_text(UPSTREAM_CONFIG)
    # Use the published image's root context and allowlist, not an unfiltered hand-made context.
    image_dir = "rate-limit-gateway" if mode == "public" else "agent-gateway"
    docker("build", "-q", "-t", identity, "-f", str(root / image_dir / "Dockerfile"), str(root))
    docker("network", "create", identity)
    try:
        if not upstream_late:
            run_upstream(identity, upstream, config)
        docker(
            "run",
            "-d",
            "--name",
            proxy,
            "--network",
            identity,
            "-p",
            "127.0.0.1::80",
            "-v",
            "/run/logos-agent-model",
            "-e",
            "LOGOS_INTERNAL_SECRET=" + secret,
            "-e",
            "LOGOS_AGENT_MODEL_GATEWAY_MODE=" + mode,
            "-e",
            "LOGOS_GATEWAY_UPSTREAM=logos-gateway:8081",
            identity,
        )
        port = docker("port", proxy, "80/tcp").split(":")[-1]
        base = "http://127.0.0.1:" + port
        wait_healthy(base, proxy)
        if upstream_late:
            run_upstream(identity, upstream, config)
        yield base, upstream, proxy
    except Exception:
        subprocess.run(["docker", "logs", proxy], check=False)
        raise
    finally:
        subprocess.run(["docker", "rm", "-fv", proxy, upstream], check=False, capture_output=True)
        subprocess.run(["docker", "network", "rm", identity], check=False, capture_output=True)
        subprocess.run(["docker", "image", "rm", identity], check=False, capture_output=True)


def test_gateway_injects_credentials_hides_issuer_and_denies_revoked_identity(gateway):
    base, upstream, _ = gateway
    request = Request(
        base + "/v1/messages",
        data=b"{}",
        headers={
            "Authorization": "Bearer attacker-key",
            "logos-key": "attacker-key",
            "logos_key": "attacker-key",
            "x-api-key": "attacker-key",
            "X-Logos-Client-Tag": "spoofed",
            "X-Logos-Agent-Inference": "cloud",
            "X-Logos-Agent-Relay-Secret": "spoofed",
        },
    )
    with urlopen(request, timeout=5) as response:
        body = json.load(response)
        assert response.headers.get("X-Logos-Agent-Token") is None
        assert response.headers.get("Authorization") is None
        assert response.headers.get("X-Logos-Agent-Relay-Secret") is None
        assert response.headers.get("X-Logos-Agent-Inference") is None
        assert response.headers["X-Test-Received-Agent-Secret"] == SECRET
    assert body["authorization"] == "Bearer test-short-lived-token"
    assert body["path"] == "/v1/messages" and body["mode"] == "local"
    assert authorizations(upstream) == ["Bearer " + SECRET]
    assert body["alternative"] == body["anthropic"] == ""
    assert body["tag"].startswith("agent:")
    for path in ("/_agent_credential", "/internal/agent_credentials", "/v1/../internal/agent_credentials", "/v1evil"):
        with pytest.raises(HTTPError) as exc:
            urlopen(base + path, timeout=5)
        assert exc.value.code == 404
    docker("exec", upstream, "touch", "/tmp/revoked")
    with pytest.raises(HTTPError) as exc:
        urlopen(request, timeout=5)
    assert exc.value.code == 403


@pytest.mark.parametrize("gateway", [(SECRET, "local", True), (SECRET, "remote", True)], indirect=True)
def test_gateway_starts_before_its_upstreams_and_serves_once_they_appear(gateway):
    # A deployment may start the gateway while it recreates the services it proxies to.
    base, _, _ = gateway
    request = Request(
        base + "/v1/messages",
        data=b"{}",
        headers={"anthropic-version": "2023-06-01", "Authorization": "Bearer session-grant"},
    )
    deadline = time.monotonic() + 30
    while True:
        try:
            with urlopen(request, timeout=5) as response:
                assert json.load(response)["path"] == "/v1/messages"
                return
        except HTTPError as exc:
            if exc.code not in (502, 503, 504) or time.monotonic() > deadline:
                raise
        time.sleep(0.5)


@pytest.mark.parametrize("gateway", [(SECRET, "local"), (SECRET, "remote")], indirect=True)
def test_only_authenticated_core_can_supply_worker_address(gateway):
    base, _, _ = gateway
    address = "fd01::192"
    for proof in ("invalid", "Bearer " + SECRET):
        request = Request(
            base + "/v1/messages",
            data=b"{}",
            headers={
                "Authorization": "Bearer session-grant",
                "X-Logos-Worker-Address": address,
                "X-Logos-Worker-Proof": proof,
            },
        )
        with urlopen(request, timeout=5) as response:
            tag = json.load(response)["tag"]
        assert (tag == "agent:" + address) == (proof == "Bearer " + SECRET)


@pytest.mark.parametrize(
    "gateway,expected_mode", [((SECRET, "local"), "local"), ((SECRET, "remote"), "cloud")], indirect=["gateway"]
)
def test_core_can_use_socket_from_a_container_without_a_network(gateway, expected_mode):
    _, _, proxy = gateway
    image = docker("inspect", "--format", "{{.Config.Image}}", proxy)
    response = docker(
        "run",
        "--rm",
        "--network",
        "none",
        "--volumes-from",
        proxy + ":ro",
        "--entrypoint",
        "curl",
        image,
        "--fail",
        "--silent",
        "--unix-socket",
        "/run/logos-agent-model/gateway.sock",
        "-d",
        "{}",
        "-H",
        "Authorization: Bearer session-grant",
        "-H",
        "X-Logos-Worker-Address: fd01::7",
        "-H",
        "X-Logos-Worker-Proof: Bearer " + SECRET,
        "http://localhost/v1/messages",
    )
    model = json.loads(response)
    assert model["mode"] == expected_mode and model["tag"] == "agent:fd01::7"
    token = "session-grant" if expected_mode == "cloud" else "test-short-lived-token"
    assert model["authorization"] == "Bearer " + token


@pytest.mark.parametrize("gateway", [HOSTILE_SECRET], indirect=True)
def test_gateway_sends_a_secret_with_configuration_syntax_unchanged(gateway):
    base, upstream, _ = gateway
    with urlopen(Request(base + "/v1/messages", data=b"{}"), timeout=5) as response:
        assert json.load(response)["authorization"] == "Bearer test-short-lived-token"
        assert response.headers["X-Test-Received-Agent-Secret"] == HOSTILE_SECRET
    assert authorizations(upstream) == ["Bearer " + HOSTILE_SECRET]


def test_gateway_refuses_a_secret_that_is_not_one_line_of_printable_ascii():
    root = Path(__file__).resolve().parents[2]
    identity = "agent-gateway-test-" + uuid.uuid4().hex[:12]
    # Use the published image's root context and allowlist, not an unfiltered hand-made context.
    docker("build", "-q", "-t", identity, "-f", str(root / "agent-gateway/Dockerfile"), str(root))
    try:
        run = subprocess.run(
            ["docker", "run", "--rm", "-e", "LOGOS_INTERNAL_SECRET=a\nproxy_pass http://evil;", identity],
            capture_output=True,
            text=True,
            timeout=60,
        )
        assert run.returncode != 0
        assert "printable ASCII" in run.stderr
    finally:
        subprocess.run(["docker", "image", "rm", identity], check=False, capture_output=True)


@pytest.mark.parametrize("gateway", [(SECRET, "remote")], indirect=True)
def test_remote_gateway_only_exposes_messages_and_replaces_control_headers(gateway):
    base, upstream, _ = gateway
    request_headers = {
        "Authorization": "Bearer opaque-session-grant",
        "Content-Type": "application/json",
        "Logos-Key": "untrusted-key",
        "X-Api-Key": "untrusted-key",
        "X-Logos-Client-Tag": "spoofed",
        "X-Logos-Agent-Relay-Secret": "spoofed",
        "X-Logos-Agent-Inference": "local",
        "Anthropic-Version": "2023-06-01",
        "Anthropic-Beta": "test-beta",
    }
    with urlopen(Request(base + "/v1/messages", data=b"{}", headers=request_headers), timeout=5) as response:
        body = json.load(response)
        assert response.headers.get("Authorization") is None
        assert response.headers.get("X-Logos-Agent-Relay-Secret") is None
        assert response.headers["X-Test-Received-Agent-Secret"] == SECRET
    assert body["authorization"] == "Bearer opaque-session-grant"
    assert body["tag"].startswith("agent:") and body["tag"] != "spoofed"
    assert body["alternative"] == body["anthropic"] == ""
    assert body["anthropic_version"] == "2023-06-01"
    assert body["anthropic_beta"] == "test-beta"
    assert body["path"] == "/v1/messages" and body["mode"] == "cloud"
    for path in (
        "/v1/models",
        "/internal/agent-inference/messages",
        "/internal/agent_credentials",
        "/v1/chat/completions",
        "/v1/messages/count_tokens",
    ):
        with pytest.raises(HTTPError) as exc:
            urlopen(Request(base + path, data=b"{}"), timeout=5)
        assert exc.value.code == 404
    with pytest.raises(HTTPError) as exc:
        urlopen(base + "/v1/messages", timeout=5)
    assert exc.value.code == 403
    assert authorizations(upstream) == []


@pytest.mark.parametrize("gateway", [(SECRET, "public")], indirect=True)
def test_public_ingress_cannot_stamp_agent_mode_or_secret(gateway):
    base, upstream, _ = gateway
    request_headers = {
        "Authorization": "Bearer ordinary-api-key",
        "X-Logos-Agent-Inference": "cloud",
        "X-Logos-Agent-Relay-Secret": "client-supplied-secret",
        "Content-Type": "application/json",
    }
    with urlopen(Request(base + "/v1/messages", data=b"{}", headers=request_headers), timeout=5) as response:
        body = json.load(response)
        assert response.headers.get("X-Test-Received-Agent-Secret") is None
    assert body["authorization"] == "Bearer ordinary-api-key"
    assert body["mode"] == ""
    assert authorizations(upstream) == []


def rendered_compose(path, *profiles, image_env=None):
    env = {key: os.environ[key] for key in ("PATH", "HOME", "DOCKER_HOST") if key in os.environ}
    env.update({key: "synthetic-test" for key in re.findall(r"\$\{([A-Z0-9_]+):\?", path.read_text())})
    for key in ("LOGOS_AGENT_IMAGE_SHA256", "LOGOS_AGENT_WORKSPACE_IMAGE_SHA256"):
        env[key] = "1" * 64
    env.update(image_env or {})
    command = ["docker", "compose", "--env-file", "/dev/null", "-f", str(path)]
    for profile in profiles:
        command.extend(["--profile", profile])
    return json.loads(subprocess.check_output([*command, "config", "--format", "json"], env=env, text=True))


@pytest.mark.parametrize("filename", ["docker-compose.yaml", "docker-compose.dev.yaml"])
def test_agent_control_plane_has_no_local_execution_mounts(filename):
    root = Path(__file__).resolve().parents[2]
    services = rendered_compose(root / filename, "agent")["services"]
    for name in ("logos-agent", "logos-agent-gateway", "logos-agent-remote-gateway"):
        assert set(services[name]["networks"]) == {"internal"}
        assert not services[name].get("ports")
    core = services["logos-agent"]
    assert all(mount["read_only"] for mount in core["volumes"])
    assert {mount["target"] for mount in core["volumes"]} == {
        "/run/secrets",
        "/var/lib/logos-agent/artifacts",
        "/var/lib/logos-agent/state",
        "/run/logos-agent-local",
        "/run/logos-agent-cloud",
    }
    assert "logos-agent-egress-proxy" not in services


@pytest.mark.parametrize("standalone", [True, False])
def test_remote_workspace_cannot_reach_the_local_model_gateway_in_compose(standalone):
    root = Path(__file__).resolve().parents[2]
    relay_image = "ghcr.io/logososs/logos-agent-model-relay@sha256:" + "2" * 64
    image_env = {"LOGOS_AGENT_MODEL_RELAY_IMAGE": relay_image} if standalone else {}
    fixture = rendered_compose(root / "logos-agent/compose.worker.yaml", image_env=image_env)
    services = fixture["services"]
    assert fixture["networks"]["agent"]["internal"]
    assert fixture["networks"]["agent-remote"]["internal"]
    assert set(services["logos-agent-gateway"]["networks"]) == {"control", "agent"}
    assert set(services["logos-agent-remote-gateway"]["networks"]) == {"control", "agent-remote"}
    for service, mode in (
        ("logos-agent-gateway", "local"),
        ("logos-agent-remote-gateway", "cloud"),
    ):
        assert services[service]["image"] == (relay_image if standalone else services["agent-worker"]["image"])
        assert services[service]["entrypoint"] == ["/usr/local/bin/logos-model-relay"]
        assert services[service]["command"] == [mode]
        assert services[service]["healthcheck"]["test"] == ["CMD", "/usr/local/bin/logos-model-relay", "healthcheck"]
    egress = services["logos-agent-egress-proxy"]
    assert egress["image"] == services["agent-worker"]["image"]
    assert egress["command"] == ["python", "-m", "app.egress_proxy", "--worker"]
    assert egress["healthcheck"]["test"] == ["CMD", "/usr/local/bin/logos-model-relay", "egress-healthcheck"]
    assert set(services["agent-worker"]["networks"]) == {"control"}
    proxy = services["logos-agent-egress-proxy"]
    assert set(proxy["networks"]) == {"proxy-egress", "agent", "agent-remote"}
    assert set(proxy["environment"]) == {"LOGOS_AGENT_EGRESS_GRANT_SOCKET"}
    mounts = proxy["volumes"]
    assert len(mounts) == 1 and mounts[0]["source"] == "egress_grants" and mounts[0]["read_only"]
    assert {
        name
        for name, service in services.items()
        if any(m.get("source") == "egress_grants" for m in service.get("volumes", []))
    } == {"agent-worker", "logos-agent-egress-proxy"}
    for name, service in services.items():
        assert not service.get("ports")
        assert "@sha256:" in service["image"]
        assert not any(
            key.startswith("DB_") or key == "LOGOS_INTERNAL_SECRET" for key in service.get("environment", {})
        )
        has_socket = any(m["target"] == "/var/run/docker.sock" for m in service.get("volumes", []))
        assert has_socket == (name == "agent-worker")
