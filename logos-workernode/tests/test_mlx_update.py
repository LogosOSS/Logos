"""Run the MLX update against an isolated installation, a fake registry and a fake launchctl."""

from __future__ import annotations

import hashlib
import json
import os
import plistlib
import shutil
import subprocess
import sys
import tarfile
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock

import httpx
import pytest

from logos_worker_node import mlx_update as update
from logos_worker_node.logos_bridge import LogosBridgeClient
from logos_worker_node.models import LogosConfig

STEP = "25682fbf-6494-48b2-b1b8-eb8170256957"
OLD = "a" * 40
NEW = "b" * 40
ORDER = {"id": STEP, "kind": "worker", "tag": "pr-123-" + NEW}
CONFIG = LogosConfig(enabled=True, logos_url="https://logos.example", shared_key="test-key")


@pytest.fixture
def root(tmp_path, monkeypatch):
    root = tmp_path / "test mac"
    for folder in ("scripts", "logs", "data", ".venv/bin"):
        (root / folder).mkdir(parents=True)
    (root / ".venv/bin/python").touch()
    (root / "BUILD_COMMIT").write_text(OLD)
    (root / ".env").write_text("LOGOS_API_KEY=test-key")
    (root / "config.yml").write_text("worker: {}")
    shutil.copyfile(update.ROOT / "scripts/bootstrap-macos.sh", root / "scripts/bootstrap-macos.sh")
    monkeypatch.setattr(update, "ROOT", root)
    monkeypatch.setenv("LOGOS_WORKER_NODE_CONFIG", str(root / "config.yml"))
    monkeypatch.setenv("LOGOS_WORKER_BACKEND", "metal")
    monkeypatch.setenv("HOME", str(tmp_path))
    return root


def test_native_macs_using_https_support_updates_by_default(root, monkeypatch):
    monkeypatch.delenv("LOGOS_WORKER_BACKEND", raising=False)
    monkeypatch.setattr(update.sys, "platform", "darwin")
    monkeypatch.setattr(update.platform, "machine", lambda: "arm64")
    assert update.supported(CONFIG)
    assert not update.supported(CONFIG.model_copy(update={"shared_key": ""}))
    assert not update.supported(CONFIG.model_copy(update={"logos_url": "http://logos.example"}))
    monkeypatch.setenv("LOGOS_WORKER_BACKEND", "cuda")
    assert not update.supported(CONFIG)
    monkeypatch.setenv("LOGOS_WORKER_BACKEND", "metal")
    monkeypatch.setattr(update.sys, "platform", "linux")
    assert not update.supported(CONFIG)


@pytest.mark.asyncio
async def test_update_command_takes_no_code_or_parameters_and_requires_capability(monkeypatch):
    app = SimpleNamespace(state=SimpleNamespace(lane_manager=SimpleNamespace(_static_lane_ids=set())))
    bridge = LogosBridgeClient(app, CONFIG)
    wake = MagicMock()
    monkeypatch.setattr(update, "wake_updater", wake)
    ws = AsyncMock()
    for supported in (False, True):
        monkeypatch.setattr(update, "supported", lambda cfg: supported)
        await bridge._send_hello(ws)
        assert ("update_mlx" in json.loads(ws.send.call_args.args[0])["actions"]) is supported
        assert not (await bridge._execute_command("update_mlx", {"tag": "latest"}))["ok"]
        assert (await bridge._execute_command("update_mlx", {}))["ok"] is supported
    wake.assert_called_once_with(CONFIG)


@pytest.mark.asyncio
async def test_orchestrator_only_worker_refuses_over_socket_before_launch(monkeypatch):
    bridge = LogosBridgeClient(SimpleNamespace(state=SimpleNamespace(lane_manager=None)), CONFIG)
    monkeypatch.setattr(update, "supported", lambda cfg: True)
    monkeypatch.setattr(update, "open_order", MagicMock(side_effect=httpx.ConnectError("unreachable")))
    run = MagicMock()
    monkeypatch.setattr(update.subprocess, "run", run)
    assert not (await bridge._execute_command("update_mlx", {}))["ok"]
    run.assert_not_called()


def test_updater_gets_no_secrets_or_remote_arguments_and_kickstart_never_interrupts_it(root, monkeypatch):
    calls = []

    def launchctl(args, **kwargs):
        calls.append(args)
        if args[1] == "bootstrap":
            job = plistlib.loads(Path(args[-1]).read_bytes())
            assert job["WorkingDirectory"] == str(root)
            assert job["ProgramArguments"] == [str(root / ".venv/bin/python"), "-m", "logos_worker_node.mlx_update"]
            assert "test-key" not in str(job)
            assert Path(args[-1]) == Path.home() / "Library/LaunchAgents/de.tum.logos.workernode.update.plist"
            assert job["QueueDirectories"] == [str(root / "data/mlx-reports")]
            assert not job.get("KeepAlive") and not job.get("RunAtLoad")
        return subprocess.CompletedProcess(args, 1 if len(calls) == 1 else 0)

    monkeypatch.setattr(update, "open_order", lambda *args: ORDER)
    monkeypatch.setattr(update.subprocess, "run", launchctl)
    update.wake_updater(CONFIG)
    update.wake_updater(CONFIG)
    assert [args[1] for args in calls] == ["print", "bootstrap", "kickstart", "print", "kickstart"]
    assert all("-k" not in args for args in calls)
    assert calls[-1][-1].endswith("/de.tum.logos.workernode.update")


def test_no_open_order_means_no_action_even_when_there_is_a_prefetch():
    def handle(request):
        assert request.url.path == "/api/deployments/deployer/poll"
        assert json.loads(request.content)["native_mlx"] is True
        assert request.headers["authorization"] == "Bearer test-key"
        return httpx.Response(200, json={"orders": [{"kind": "core"}], "prefetch": ORDER})

    with httpx.Client(transport=httpx.MockTransport(handle), base_url=CONFIG.logos_url) as client:
        assert update.open_order(client, CONFIG.shared_key) is None


class Logos:
    def __init__(self):
        self.reports = []
        self.calls = []
        self.refuse = False
        self.version = NEW
        self.lease_lost = False

    def handle(self, request):
        body = json.loads(request.content)
        action = request.url.path.split("/")[-1]
        self.calls.append(action)
        if action == "report":
            assert request.headers["authorization"] == "Bearer test-key"
            self.reports.append(body["deployments"][0])
            return httpx.Response(200, json={"acked": [STEP]})
        assert body == {"deployment_id": STEP, "shared_key": "test-key"}
        if action == "release":
            return httpx.Response(200, json={"status": "released"})
        assert action in {"status", "cordon"}
        before_swap = self.reports[-1]["phase"] != "verifying" and self.reports[-1]["phase"] != "rolling_back"
        if action == "status" and self.lease_lost:
            return httpx.Response(200, json={"status": "no_lease"})
        if self.refuse:
            return httpx.Response(200, json={"status": "denied", "reason": "lease_revoked"})
        return httpx.Response(
            200,
            json={
                "status": "granted" if action == "cordon" else "leased",
                "online": True,
                "session_id": self.session(action, before_swap),
                "first_status_received": True,
                "version_checksum": self.version,
                "drained": True,
                "in_flight": {"orchestrator": 0, "worker": 0},
                "sole_replica_models": [],
            },
        )

    def session(self, action, before_swap):
        if self.reports[-1]["phase"] == "rolling_back" and action == "status":
            return "restored"
        return "old" if before_swap else "new"

    def run(self, **overrides):
        with httpx.Client(transport=httpx.MockTransport(self.handle), base_url=CONFIG.logos_url) as client:
            update.Deployment(client, CONFIG.shared_key, {**ORDER, **overrides}).run()
        return self.reports[-1]


@pytest.mark.parametrize("tag", ["previous", "prefetched", "../bad", "one; echo test", "-x", "a" * 129, OLD])
def test_bad_tags_and_unchanged_build_do_not_start_bootstrap(root, monkeypatch, tag):
    popen = MagicMock()
    monkeypatch.setattr(update.subprocess, "Popen", popen)
    result = Logos().run(tag=tag)
    assert result.get("outcome") == "unchanged" if tag == OLD else result.get("rejected")
    popen.assert_not_called()


@pytest.fixture
def registry(root, tmp_path, monkeypatch):
    # All commands with host effects are stubs. The real bootstrap still downloads, verifies, extracts
    # and waits for permission to replace the worker.
    tools = tmp_path / "bin"
    tools.mkdir()
    monkeypatch.setenv("PATH", str(tools) + os.pathsep + os.environ["PATH"])
    plist = tmp_path / "Library/LaunchAgents/de.tum.logos.workernode.plist"
    plist.parent.mkdir(parents=True)
    plist.write_text("original")
    payload = tmp_path / "payload"
    (payload / "scripts").mkdir(parents=True)
    (payload / "requirements-standalone.lock").touch()
    (payload / "BUILD_COMMIT").write_text(NEW)
    # Force the equal-size, equal-timestamp case that rsync would otherwise skip.
    for folder in (root, payload):
        os.utime(folder / "BUILD_COMMIT", (1700000000, 1700000000))
    (payload / "scripts/install-macos.sh").write_text('[[ ! -e "$HOME/install-failed" ]]')
    (payload / "scripts/launchd-agent.plist.template").write_text("test")
    layer = tmp_path / "layer.tar.gz"
    with tarfile.open(layer, "w:gz") as archive:
        archive.add(payload, arcname="payload")
    digest = hashlib.sha256(layer.read_bytes()).hexdigest()
    (tmp_path / "manifest").write_text(json.dumps({"layers": [{"digest": "sha256:" + digest}]}))

    def stub(name, script):
        path = tools / name
        path.write_text("#!/bin/bash\nset -eu\n" + script)
        path.chmod(0o755)

    stub("uv", "exit 1")
    if sys.platform != "darwin":
        stub("cp", 'if [[ "$1" == -cRp ]]; then shift; exec /bin/cp -Rp "$@"; fi; exec /bin/cp "$@"')
    stub("uname", 'if [[ "$1" == -s ]]; then echo Darwin; else echo arm64; fi')
    stub("launchctl", 'echo "$1" >> "$HOME/launches"')
    stub("pmset", 'touch "$HOME/unexpected"')
    stub("brew", 'touch "$HOME/unexpected"')
    if sys.platform != "darwin":
        stub("rsync", 'cp -R "${@:$#-1:1}." "${!#}"')
    stub(
        "curl",
        """
echo "$@" >> "$HOME/requests"
case "$*" in
    *"/token?"*) [[ ! -e "$HOME/offline" ]] || exit 6; echo '{"token":"test"}' ;;
    *"/manifests/"*) cp "$HOME/manifest" "${!#}" ;;
    *"/blobs/"*) [[ ! -e "$HOME/drop" ]] || exit 28; cp "$HOME/layer.tar.gz" "${!#}" ;;
    *) exit 1 ;;
esac
""",
    )
    return tmp_path


@pytest.mark.parametrize("fault", ["offline", "drop", "corrupt", "mismatch", "revoked", "lost"])
def test_failed_download_or_drain_leaves_live_installation_untouched(registry, root, fault):
    (registry / fault).touch()
    if fault == "corrupt":
        (registry / "layer.tar.gz").write_bytes(b"partial")
    logos = Logos()
    logos.refuse = fault == "revoked"
    logos.lease_lost = fault == "lost"
    result = logos.run(tag="c" * 40 if fault == "mismatch" else ORDER["tag"])
    assert result["outcome"] == "failed"
    if logos.lease_lost or logos.refuse:
        assert result["failure"] == "drain_failed"
        assert "release" in logos.calls
    else:
        assert result["failure"] == "pull_failed"
        assert "cordon" not in logos.calls
    assert (root / "BUILD_COMMIT").read_text() == OLD
    assert not (registry / "launches").exists()
    assert not (registry / "unexpected").exists()
    assert "--connect-timeout 10" in (registry / "requests").read_text()


def test_real_bootstrap_installs_plan_tag_after_drain_and_verifies_new_session(registry, root):
    logos = Logos()
    result = logos.run()
    assert result["outcome"] == "succeeded"
    assert [r["phase"] for r in logos.reports] == ["pulling", "draining", "swapping", "verifying", "done"]
    assert logos.calls[-3:] == ["status", "release", "report"]
    assert "/manifests/" + ORDER["tag"] in (registry / "requests").read_text()
    assert (registry / "launches").read_text().splitlines() == ["list", "bootout", "bootstrap"]
    assert (root / "BUILD_COMMIT").read_text() == NEW
    assert (root / ".env").read_text() == "LOGOS_API_KEY=test-key"
    assert not (registry / "unexpected").exists()


def test_dependency_failure_after_the_swap_restores_without_another_download(registry, root):
    (registry / "install-failed").touch()
    logos = Logos()
    logos.version = OLD
    result = logos.run()
    assert result["outcome"] == "rolled_back"
    assert result["failure"] == "swap_failed"
    assert (root / "BUILD_COMMIT").read_text() == OLD
    assert (registry / "requests").read_text().count("/manifests/") == 1
    assert (registry / "launches").read_text().splitlines()[-1] == "bootstrap"
    assert "release" in logos.calls
    assert not list((root / "data").glob("mlx-backup-*"))


@pytest.mark.parametrize(
    "stale",
    [
        {"session_id": "old"},
        {"session_id": None},
        {"online": False},
        {"first_status_received": False},
        {"version_checksum": OLD},
    ],
)
def test_verification_requires_a_fresh_connected_session_and_the_expected_build(root, monkeypatch, stale):
    deployment = update.Deployment(MagicMock(), CONFIG.shared_key, ORDER)
    status = {"session_id": "new", "online": True, "first_status_received": True, "version_checksum": NEW}
    maintenance = MagicMock(side_effect=[{**status, **stale}, status])
    monkeypatch.setattr(deployment, "maintenance", maintenance)
    monkeypatch.setattr(update.time, "sleep", lambda delay: None)
    deployment.verify("old", NEW)
    assert maintenance.call_count == 2
    assert deployment.version == NEW


def test_a_busy_node_waits_for_its_turn_and_finishes_requests_before_the_swap(root, monkeypatch):
    deployment = update.Deployment(MagicMock(), CONFIG.shared_key, ORDER)
    deployment.client.post.return_value.json.return_value = {"acked": [STEP]}
    draining = {
        "status": "granted",
        "online": True,
        "first_status_received": True,
        "session_id": "old",
        "drained": False,
        "in_flight": {"worker": 2, "orchestrator": 3},
        "sole_replica_models": [],
    }
    maintenance = MagicMock(
        side_effect=[
            {"status": "denied", "reason": "another_node_in_maintenance"},
            draining,
            {**draining, "drained": True},
        ]
    )
    monkeypatch.setattr(deployment, "maintenance", maintenance)
    monkeypatch.setattr(update.time, "sleep", lambda delay: None)
    assert deployment.drain() == "old"
    assert deployment.item["drained_requests"] == 3
    assert maintenance.call_count == 3


def test_rollback_waits_for_a_new_lease_and_the_replacement_to_drain(root, monkeypatch):
    deployment = update.Deployment(MagicMock(), CONFIG.shared_key, ORDER)
    deployment.old_session = "original"
    monkeypatch.setattr(deployment, "report", MagicMock())
    monkeypatch.setattr(update.time, "sleep", lambda delay: None)
    ready = {
        "status": "granted",
        "drained": True,
        "online": True,
        "first_status_received": True,
        "session_id": "replacement",
        "in_flight": {"orchestrator": 0, "worker": 0},
    }
    maintenance = MagicMock(
        side_effect=[
            {**ready, "drained": False, "in_flight": {"worker": 1}},
            {**ready, "first_status_received": False},
            ready,
        ]
    )
    monkeypatch.setattr(deployment, "maintenance", maintenance)
    restored = MagicMock()
    monkeypatch.setattr(deployment.backup, "restore", lambda: restored(maintenance.call_count))
    verified = MagicMock()
    monkeypatch.setattr(deployment, "verify", verified)
    assert deployment.rollback("verify_failed")[0] == "rolled_back"
    assert [call.args for call in maintenance.call_args_list] == [("cordon",)] * 3
    restored.assert_called_once_with(3)
    verified.assert_called_once_with("replacement", OLD)


@pytest.mark.parametrize("reason", ["denied", "unreachable", "timeout"])
def test_failed_rollback_drain_keeps_the_backup_and_does_not_stop_the_replacement(root, monkeypatch, reason):
    deployment = update.Deployment(MagicMock(), CONFIG.shared_key, ORDER)
    deployment.client.post.return_value.json.return_value = {"acked": [STEP]}
    deployment.backup.directory.mkdir()

    def install():
        deployment.old_session = "original"
        deployment.item["phase"] = "verifying"
        raise RuntimeError("verification failed")

    def maintenance(action):
        if action == "release":
            return {}
        assert action == "cordon"
        if reason == "unreachable":
            raise httpx.ConnectError("unavailable")
        if reason == "timeout":
            return {"status": "granted", "drained": False}
        return {"status": "denied", "reason": "lease_revoked"}

    if reason == "timeout":
        clock = SimpleNamespace(monotonic=MagicMock(side_effect=range(0, 10000, 500)), sleep=lambda _: None)
        monkeypatch.setattr(update, "time", clock)
    monkeypatch.setattr(deployment, "install", install)
    monkeypatch.setattr(deployment, "maintenance", maintenance)
    restore = MagicMock()
    monkeypatch.setattr(deployment.backup, "restore", restore)
    deployment.run()
    restore.assert_not_called()
    assert deployment.backup.directory.exists()
    assert deployment.item["failure"] == "rollback_failed"


def test_rollback_can_recover_when_bootstrap_left_no_worker_session(root, monkeypatch):
    deployment = update.Deployment(MagicMock(), CONFIG.shared_key, ORDER)
    deployment.old_session = "original"
    offline = {"status": "granted", "drained": True, "online": False, "session_id": None, "in_flight": {"worker": 0}}
    monkeypatch.setattr(deployment, "maintenance", MagicMock(return_value=offline))
    assert deployment.drain_for_rollback() == "original"


@pytest.mark.parametrize("outcome", ["succeeded", "rolled_back", "failed"])
def test_runner_restarts_replay_the_same_terminal_report_until_acknowledged(root, monkeypatch, outcome):
    deliveries = []
    replies = [503, 503, 503, 200, 200]

    def handle(request):
        assert request.url.path == "/api/deployments/deployer/report"
        assert request.headers["authorization"] == "Bearer test-key"
        pending = update.report_queue() / f"{STEP}.json"
        assert "test-key" not in pending.read_text()
        assert json.loads(pending.read_text()) == json.loads(request.content)
        deliveries.append(json.loads(request.content))
        status = replies.pop(0)
        return httpx.Response(status, json={"acked": ["other"] if replies else [STEP]})

    client = httpx.Client
    monkeypatch.setattr(update, "load_config", lambda: SimpleNamespace(logos=CONFIG))
    monkeypatch.setattr(update.httpx, "Client", lambda **kw: client(transport=httpx.MockTransport(handle), **kw))
    monkeypatch.setattr(update.time, "sleep", lambda delay: None)
    with update.httpx.Client(base_url=CONFIG.logos_url) as session:
        deployment = update.Deployment(session, CONFIG.shared_key, ORDER)
        deployment.report("done", "Terminal result", outcome=outcome, finished_at=update._now())
    assert len(deliveries) == 3
    (root / "BUILD_COMMIT").write_text(NEW)
    with pytest.raises(RuntimeError, match="acknowledge"):
        update.main()
    update.main()
    assert deliveries == [deliveries[0]] * 5
    assert deliveries[0]["version"] == OLD
    assert deliveries[0]["deployments"][0]["outcome"] == outcome
    assert not list(update.report_queue().iterdir())
