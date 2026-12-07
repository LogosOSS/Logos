"""Regression tests for the deployment command's readiness decision and operator output."""

import json
import runpy
import subprocess
import time
from pathlib import Path
from unittest.mock import Mock

import pytest

SCRIPT = Path(__file__).resolve().parents[1] / "check-dev-core-readiness.py"


def reply(stdout="", stderr="", code=0):
    return subprocess.CompletedProcess([], code, stdout.encode(), stderr.encode())


def health(status, local, cloud, http_code):
    body = json.dumps({"status": status, "local_models": local, "cloud_models": cloud})
    return reply(f"{body}\n{http_code}")


@pytest.fixture
def run_deploy(monkeypatch):
    elapsed = 0

    def sleep(seconds):
        nonlocal elapsed
        elapsed += seconds

    monkeypatch.setattr(time, "sleep", sleep)
    monkeypatch.setattr(time, "monotonic", lambda: elapsed)

    def invoke(command):
        monkeypatch.setattr(subprocess, "run", command)
        runpy.run_path(str(SCRIPT), run_name="__main__")

    return invoke


@pytest.mark.parametrize(
    "routed,check_inventory",
    [
        (health("UP", "UP", "UP", 200), False),
        (health("UP", "UP", "DOWN", 200), False),
        (health("DEGRADED", "DOWN", "UP", 503), False),
        (health("DEGRADED", "DOWN", "DEGRADED", 503), False),
        (health("DEGRADED", "UP", "DEGRADED", 503), False),
        (health("DEGRADED", "UP", "DOWN", 503), False),
        (health("DOWN", "DOWN", "UP", 503), False),
        (health("DOWN", "DOWN", "DOWN", 503), True),
    ],
)
def test_rollout_waits_for_the_published_port_and_recovers_from_a_502(run_deploy, routed, check_inventory):
    port = reply("0.0.0.0:8443\n")
    responses = [reply(), port, reply("Bad gateway\n502"), port, routed]
    calls = Mock(side_effect=responses + ([reply()] if check_inventory else []))
    run_deploy(calls)
    commands = [call.args[0] for call in calls.call_args_list]
    assert commands[0] == commands[1] == commands[3] == ["docker", "port", "traefik", "443/tcp"]
    assert commands[2][-1] == commands[4][-1] == "https://127.0.0.1:8443/health"
    if check_inventory:
        assert commands[-1][:3] == ["docker", "exec", "logos-orchestrator"]
        assert "db.list_local_providers()" in commands[-1][-1] and "db.get_all_deployments()" in commands[-1][-1]


@pytest.mark.parametrize(
    "routed,reason",
    [
        (reply("Bad gateway\n502"), "HTTP 502"),
        (reply('{"status":"UP"}\n200'), "HTTP 200"),
        (health("DEGRADED", "DOWN", "DOWN", 503), "HTTP 503"),
        (health("DEGRADED", "DOWN", "UP", 200), "HTTP 200"),
        (health("DOWN", "DOWN", "DOWN", 503), "inventory read failed"),
    ],
)
def test_timeout_aborts_and_only_emits_filtered_startup_evidence(run_deploy, capsys, routed, reason):
    def command(args, **kwargs):
        if args[:2] == ["docker", "port"]:
            return reply("[::]:8443")
        if args[0] == "curl":
            return routed
        if args[:2] == ["docker", "inspect"]:
            return reply("state=running exit=0 oom=false restarts=0")
        if args[:2] == ["docker", "logs"]:
            return reply(
                stderr="Loading embedding model: PRIVATE_EXAMPLE\n"
                '  File "/app/src/logos/main.py", line 123, in lifespan\n'
                "huggingface_hub.errors.HfHubHTTPError: 403 https://huggingface.co/example?token=PRIVATE_EXAMPLE\n"
                "POST /v1/chat/completions PRIVATE_EXAMPLE"
            )
        assert args[:3] == ["docker", "exec", "logos-orchestrator"]
        return reply("503") if args[3] == "curl" else reply(stderr="PRIVATE_EXAMPLE", code=1)

    with pytest.raises(SystemExit) as failure:
        run_deploy(command)
    assert failure.value.code == 1
    output = capsys.readouterr().err
    assert "120 seconds" in output and reason in output
    assert "logos-orchestrator state=running" in output and "Container /health: HTTP 503" in output
    assert "Last startup marker: Loading embedding model" in output
    assert "logos/main.py:123" in output and "HfHubHTTPError host=huggingface.co HTTP 403" in output
    assert all(text not in output for text in ("https://", "PRIVATE_EXAMPLE", "/v1/chat/completions"))


def test_unavailable_docker_still_returns_a_failure_and_a_diagnostic(run_deploy, capsys):
    with pytest.raises(SystemExit) as failure:
        run_deploy(Mock(side_effect=OSError("PRIVATE_EXAMPLE")))
    assert failure.value.code == 1
    output = capsys.readouterr().err
    assert "probe or inventory check unavailable" in output and "logos-orchestrator unavailable" in output
    assert "Container /health: unreachable" in output and "Startup diagnostics unavailable" in output
    assert "PRIVATE_EXAMPLE" not in output
