"""One-shot deployment of the native MLX worker, independent of the worker's launchd job."""

from __future__ import annotations

import json
import os
import platform
import plistlib
import re
import shutil
import signal
import subprocess
import sys
import tempfile
import time
from datetime import datetime, timezone
from pathlib import Path
from uuid import UUID

import httpx

from logos_worker_node.config import load_config
from logos_worker_node.metal import default_metal_venv, is_metal_backend
from logos_worker_node.models import LogosConfig

ACTION = "update_mlx"
ROOT = Path(__file__).resolve().parents[1]
LABEL = "de.tum.logos.workernode"
DEPLOYER = "/api/deployments/deployer"
MAINTENANCE = "/logosdb/providers/logosnode/node-maintenance"
IMAGE = "ghcr.io/logososs/logos-workernode-mlx"
SHA = re.compile(r"[0-9a-f]{40}")
COMMIT_TAG = re.compile(r"(?:pr-[0-9]+-)?([0-9a-f]{40})")
TAG = re.compile(r"[A-Za-z0-9_][A-Za-z0-9._-]{0,127}")


def supported(cfg: LogosConfig) -> bool:
    """Native Apple Silicon installations with an authenticated HTTPS connection support remote updates."""
    return (
        sys.platform == "darwin"
        and platform.machine() == "arm64"
        and is_metal_backend()
        and cfg.logos_url.startswith("https://")
        and bool(cfg.shared_key)
        and Path(os.getenv("LOGOS_WORKER_NODE_CONFIG", "")).resolve() == ROOT / "config.yml"
        and (ROOT / "BUILD_COMMIT").is_file()
        and (ROOT / ".venv/bin/python").is_file()
        and (ROOT / "scripts/bootstrap-macos.sh").is_file()
    )


def report_queue() -> Path:
    return ROOT / "data" / "mlx-reports"


def wake_updater(cfg: LogosConfig) -> None:
    """Register one on-demand job. A kickstart without -k leaves an active update alone."""
    # A worker with access to the orchestrator alone cannot send deployment reports.
    # Refuse over the live socket so Logos can close the step without waiting for a timeout.
    with httpx.Client(base_url=cfg.logos_url, timeout=5) as client:
        if not open_order(client, cfg.shared_key):
            return
    domain = f"gui/{os.getuid()}"
    label = LABEL + ".update"
    target = f"{domain}/{label}"
    if subprocess.run(["/bin/launchctl", "print", target], capture_output=True, timeout=5).returncode:
        # Keep the credentials in .env. The job must survive bootout of the worker itself.
        report_queue().mkdir(mode=0o700, parents=True, exist_ok=True)
        job = {
            # Running orders are never polled again. Relaunch while an acknowledgement is missing.
            "QueueDirectories": [str(report_queue())],
            "ThrottleInterval": 30,
            "Label": label,
            "WorkingDirectory": str(ROOT),
            "ProgramArguments": [str(ROOT / ".venv/bin/python"), "-m", "logos_worker_node.mlx_update"],
            "EnvironmentVariables": {
                "LOGOS_WORKER_NODE_CONFIG": str(ROOT / "config.yml"),
                "LOGOS_METAL_VENV": default_metal_venv(),
                "PATH": f"/opt/homebrew/bin:/usr/local/bin:{Path.home()}/.local/bin:/usr/bin:/bin:/usr/sbin:/sbin",
            },
            "StandardOutPath": str(ROOT / "logs/update.log"),
            "StandardErrorPath": str(ROOT / "logs/update.log"),
        }
        # Register again on login even if the worker has no new deployment orders.
        plist = Path.home() / "Library" / "LaunchAgents" / f"{label}.plist"
        plist.parent.mkdir(parents=True, exist_ok=True)
        with tempfile.NamedTemporaryFile(dir=plist.parent, delete=False) as pending:
            plistlib.dump(job, pending)
        Path(pending.name).replace(plist)
        subprocess.run(["/bin/launchctl", "bootstrap", domain, str(plist)], check=True, timeout=5)
    subprocess.run(["/bin/launchctl", "kickstart", target], check=True, timeout=5)


def _now() -> str:
    return datetime.now(timezone.utc).isoformat()


class Backup:
    """Keep local copies until the replacement connects. Recovery must work without the registry."""

    def __init__(self, step_id: str):
        self.directory = ROOT / "data" / f"mlx-backup-{step_id}"
        self.plist = Path.home() / "Library" / "LaunchAgents" / f"{LABEL}.plist"
        # Only the payload and managed runtimes. Never replace local config, secrets, cache or model data.
        self.paths = [
            ROOT / name
            for name in (
                "logos_worker_node",
                "scripts",
                "tools",
                "requirements-standalone.lock",
                "config.example.mlx.yml",
                "BUILD_COMMIT",
                ".venv",
            )
            if (ROOT / name).exists()
        ]
        self.paths.append(self.plist)
        metal = Path.home() / ".venv-vllm-metal"
        if metal.is_dir() and not metal.is_symlink() and Path(default_metal_venv()).resolve() == metal.resolve():
            self.paths.append(metal)

    def save(self) -> None:
        # Restoration uses same-volume renames. Check that constraint before touching the agent.
        device = self.directory.parent.stat().st_dev
        if any(path.lstat().st_dev != device for path in self.paths):
            raise RuntimeError("The MLX backup and worker files must be on the same volume")
        self.directory.mkdir(mode=0o700)
        # macOS cp -c clones on APFS. A failed copy is still before the drain.
        try:
            subprocess.run(["cp", "-cRp", *self.paths, self.directory], check=True, timeout=300)
        except Exception:
            self.discard()
            raise

    def restore(self) -> None:
        domain = f"gui/{os.getuid()}"
        target = f"{domain}/{LABEL}"
        if not subprocess.run(["launchctl", "print", target], capture_output=True, timeout=5).returncode:
            subprocess.run(["launchctl", "bootout", target], check=True, timeout=30)
        for path in self.paths:
            if path.exists() or path.is_symlink():
                path.rename(self.directory / f"failed-{path.name}")
            (self.directory / path.name).rename(path)
        subprocess.run(["launchctl", "bootstrap", domain, self.plist], check=True, timeout=30)

    def discard(self) -> None:
        shutil.rmtree(self.directory, ignore_errors=True)


def save_result(version: str, item: dict) -> Path:
    """Publish a complete report to launchd's queue before the first delivery attempt."""
    queue = report_queue()
    queue.mkdir(mode=0o700, parents=True, exist_ok=True)
    path = queue / f"{item['id']}.json"
    with tempfile.NamedTemporaryFile(mode="w", dir=queue.parent, delete=False) as pending:
        json.dump({"kind": "worker", "version": version, "deployments": [item]}, pending)
        pending.flush()
        os.fsync(pending.fileno())
    Path(pending.name).replace(path)
    return path


def send_report(client: httpx.Client, key: str, body: dict) -> None:
    response = client.post(f"{DEPLOYER}/report", headers={"Authorization": f"Bearer {key}"}, json=body)
    response.raise_for_status()
    acked = response.json().get("acked")
    if not isinstance(acked, list) or body["deployments"][0]["id"] not in acked:
        raise RuntimeError("Logos did not acknowledge the deployment")


def deliver_result(client: httpx.Client, key: str, path: Path) -> None:
    send_report(client, key, json.loads(path.read_text()))
    path.unlink()


class Deployment:
    """The deployer API owns the order. The orchestrator owns the drain and observes the replacement."""

    def __init__(self, client: httpx.Client, key: str, order: dict):
        self.client = client
        self.key = key
        self.tag = order["tag"]
        self.item = {
            "id": str(UUID(order["id"])),
            "requested_by": order.get("requested_by"),
            "started_at": _now(),
            "events": [],
        }
        self.last_report = 0.0
        self.version = (ROOT / "BUILD_COMMIT").read_text().strip()
        self.backup = Backup(self.item["id"])
        self.old_session: str | None = None

    def report(self, phase: str, message: str, **fields) -> None:
        self.item.update(phase=phase, message=message, **fields)
        self.item["events"].append({"at": _now(), "phase": phase, "note": message})
        pending = save_result(self.version, self.item) if phase == "done" or fields.get("rejected") else None
        # A late progress report must not prevent a recovery or roll back a healthy worker.
        for delay in (0, 2, 5):
            if delay:
                time.sleep(delay)
            try:
                if pending:
                    deliver_result(self.client, self.key, pending)
                else:
                    self.send()
                return
            except (httpx.HTTPError, ValueError, KeyError, RuntimeError) as exc:
                print(f"MLX report failed during {phase}: {exc}", file=sys.stderr)
        if not pending and phase not in {"rolling_back", "verifying"}:
            raise RuntimeError(f"Could not report {phase} to Logos")

    def send(self) -> None:
        send_report(self.client, self.key, {"kind": "worker", "version": self.version, "deployments": [self.item]})
        self.last_report = time.monotonic()

    def maintenance(self, action: str) -> dict:
        response = self.client.post(
            f"{MAINTENANCE}/{action}", json={"shared_key": self.key, "deployment_id": self.item["id"]}
        )
        response.raise_for_status()
        return response.json()

    def drain(self) -> str:
        self.report("draining", "Waiting for a maintenance lease and for in-flight requests to finish.")
        deadline = time.monotonic() + 7200
        granted_at = None
        while time.monotonic() < deadline:
            status = self.maintenance("cordon")
            if status["status"] == "granted":
                if granted_at is None:
                    granted_at = time.monotonic()
                    deadline = granted_at + 900
                    self.item["drained_requests"] = max(status["in_flight"].values())
                    self.item["sole_replica_models"] = status["sole_replica_models"]
                if status["online"] and status["first_status_received"] and status["drained"] and status["session_id"]:
                    self.item["drain_seconds"] = int(time.monotonic() - granted_at)
                    return status["session_id"]
            elif granted_at is not None or status.get("reason") in {
                "lease_revoked",
                "lease_duration_exceeded",
                "deployment_history_full",
            }:
                break
            if time.monotonic() - self.last_report >= 20:
                self.send()
            time.sleep(5)
        raise RuntimeError("Could not drain the worker")

    def verify(self, old_session: str, expected: str) -> None:
        deadline = time.monotonic() + 300
        while time.monotonic() < deadline:
            try:
                status = self.maintenance("status")
                if (
                    status.get("session_id")
                    and status["session_id"] != old_session
                    and status["online"]
                    and status["first_status_received"]
                    and status.get("version_checksum") == expected
                ):
                    self.version = expected
                    return
            except (httpx.HTTPError, ValueError):
                pass
            time.sleep(5)
        raise RuntimeError("The new worker did not report the expected build")

    def _stage_and_drain(self, process: subprocess.Popen, ready: Path) -> str:
        deadline = time.monotonic() + 300
        while not ready.exists():
            if process.poll() is not None or time.monotonic() >= deadline:
                raise RuntimeError("MLX image download failed")
            time.sleep(1)
        expected = ready.read_text().strip()
        pinned = COMMIT_TAG.fullmatch(self.tag)
        if not SHA.fullmatch(expected) or (pinned and pinned[1] != expected):
            raise RuntimeError("Unexpected MLX build")
        self.backup.save()
        try:
            old_session = self.drain()
            self.report("swapping", "Installing the MLX worker.")
            # Reporting can take time. A restart of the orchestrator or an admin release
            # invalidates the earlier drain. Check again immediately before bootout.
            status = self.maintenance("status")
            if (
                status["status"] != "leased"
                or not status["drained"]
                or not status["online"]
                or status["session_id"] != old_session
            ):
                raise RuntimeError("Lost the drain before the swap")
        except Exception:
            self.backup.discard()
            raise
        self.old_session = old_session
        return expected

    def install(self) -> None:
        """Stage with the installed bootstrap. Grant permission to stop the worker only after a drain."""
        with tempfile.TemporaryDirectory() as directory:
            ready = Path(directory) / "ready"
            env = {
                "HOME": str(Path.home()),
                "PATH": os.environ["PATH"],
                "LOGOS_MLX_HOME": str(ROOT),
                "LOGOS_METAL_VENV": default_metal_venv(),
                "LOGOS_MLX_UPDATE_READY": str(ready),
            }
            command = [
                "/bin/bash",
                str(ROOT / "scripts/bootstrap-macos.sh"),
                f"{IMAGE}:{self.tag}",
                "--no-deps",
                "--no-power-settings",
            ]
            with subprocess.Popen(command, env=env, stdin=subprocess.PIPE, start_new_session=True) as process:
                try:
                    expected = self._stage_and_drain(process, ready)
                    process.stdin.write(b"install\n")
                    process.stdin.close()
                    if process.wait(timeout=1200):
                        raise RuntimeError("MLX bootstrap failed")
                finally:
                    if process.poll() is None:
                        # EOF cancels a staged bootstrap. On timeout stop its children before restore.
                        process.stdin.close()
                        try:
                            process.wait(timeout=5)
                        except subprocess.TimeoutExpired:
                            os.killpg(process.pid, signal.SIGKILL)
        self.report("verifying", "Waiting for the new session and its first runtime status.")
        self.verify(self.old_session, expected)

    def drain_for_rollback(self) -> str:
        """A restarted orchestrator can route work to the replacement during verification."""
        deadline = time.monotonic() + 900
        while time.monotonic() < deadline:
            status = self.maintenance("cordon")
            if status["status"] != "granted":
                raise RuntimeError("No maintenance lease for rollback")
            if status["drained"] and not any(status["in_flight"].values()):
                if status["online"] and status["session_id"] and status["first_status_received"]:
                    return status["session_id"]
                # A failed bootstrap may have stopped the worker without starting another.
                if not status["online"] and status["session_id"] is None:
                    return self.old_session
            time.sleep(5)
        raise RuntimeError("Could not confirm a fresh drain for rollback")

    def rollback(self, failure: str) -> tuple[str, str, str]:
        self.report("rolling_back", "Restoring the previous installation from the Mac.")
        try:
            previous = self.drain_for_rollback()
            self.backup.restore()
            self.verify(previous, self.version)
            return "rolled_back", failure, "MLX update failed. The previous build is running again."
        except Exception as exc:
            print(f"MLX recovery failed: {exc}", file=sys.stderr)
            return "failed", "rollback_failed", "Check the MLX worker and logs/update.log on the Mac."

    def run(self) -> None:
        if not isinstance(self.tag, str) or not TAG.fullmatch(self.tag) or self.tag in {"previous", "prefetched"}:
            self.report("queued", "Invalid MLX tag.", rejected="Invalid MLX tag.")
            return
        pinned = COMMIT_TAG.fullmatch(self.tag)
        if pinned and pinned[1] == self.version:
            self.report("done", "This build is already running.", outcome="unchanged", finished_at=_now())
            return
        try:
            self.report("pulling", "Downloading and checking the MLX image.")
            self.install()
            outcome, failure, message = "succeeded", None, "The new MLX worker connected and reported its build."
        except Exception as exc:
            print(f"MLX update failed: {exc}", file=sys.stderr)
            outcome = "failed"
            failure, message = {
                "pulling": (
                    "pull_failed",
                    "Could not stage the MLX image. Check internet access. Worker left running.",
                ),
                "draining": ("drain_failed", "Could not drain the worker. Worker left running."),
                "swapping": ("swap_failed", "MLX installation failed. Check logs/update.log on the Mac."),
                "verifying": (
                    "verify_failed",
                    "The new MLX build did not reconnect. Check logs/update.log on the Mac.",
                ),
            }[self.item["phase"]]
            if self.old_session is not None:
                outcome, failure, message = self.rollback(failure)
            elif self.item["phase"] == "swapping":
                failure, message = "drain_failed", "Could not confirm the drain. Worker left running."
        finally:
            if self.item["phase"] != "pulling":
                try:
                    self.maintenance("release")
                except (httpx.HTTPError, ValueError):
                    print("Could not release the maintenance lease", file=sys.stderr)
        if failure != "rollback_failed" and self.old_session is not None:
            self.backup.discard()
        self.report("done", message, outcome=outcome, failure=failure, finished_at=_now())


def open_order(client: httpx.Client, key: str) -> dict | None:
    """Only orders released by Logos after the core succeeds are eligible for installation."""
    response = client.post(
        f"{DEPLOYER}/poll",
        headers={"Authorization": f"Bearer {key}"},
        json={"kind": "worker", "wait_s": 0, "native_mlx": True},
    )
    response.raise_for_status()
    return next((order for order in response.json()["orders"] if order["kind"] == "worker"), None)


def main() -> None:
    """Fetch an outstanding order directly from the configured Logos. Ignore prefetch announcements."""
    cfg = load_config().logos
    if not cfg.logos_url.startswith("https://") or not cfg.shared_key:
        return
    with httpx.Client(base_url=cfg.logos_url, timeout=10) as client:
        pending = sorted(report_queue().glob("*.json"))
        if pending:
            for path in pending:
                deliver_result(client, cfg.shared_key, path)
            return
        if not supported(cfg):
            return
        order = open_order(client, cfg.shared_key)
        if order:
            Deployment(client, cfg.shared_key, order).run()


if __name__ == "__main__":
    main()
