import os
import stat
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path
from unittest.mock import patch

from logos_snapshot_cluster import SnapshotError
from logos_snapshot_resources import EngineConfig, source_pod
from serve import START_WORKER
from snapshot_journal import DeploymentJournal, new_receipt, read_receipt, state_name


class PrivateRecords(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.parent = Path(temporary.name)
        self.root = self.parent / "records"
        self.root.mkdir(mode=0o700)
        self.enterContext(patch.dict(os.environ, {"LOGOS_SNAPSHOT_STATE_DIR": str(self.root)}))

    def test_existing_absolute_and_relative_names_select_the_same_private_record(self):
        absolute = self.root / "capture.json"
        self.assertEqual(state_name(absolute), state_name("capture.json"))
        with new_receipt(absolute) as stream:
            stream.write('{"uid":"capture"}')
        self.assertEqual(read_receipt("capture.json"), {"uid": "capture"})
        self.assertEqual(stat.S_IMODE(absolute.stat().st_mode), 0o600)
        for value in (self.parent / "other.json", "../capture.json", "sub/file.json", ".private.json", "file.lock"):
            with self.subTest(value=value), self.assertRaises(ValueError):
                state_name(value)

    def test_journal_and_lock_refuse_links_to_external_files(self):
        outside = self.parent / "external"
        outside.write_text('{"scope":"preserve"}')
        for base, filename in (("engine.json", "engine.json"), ("lane.json", "lane.json.lock")):
            path = self.root / filename
            path.symlink_to(outside)
            with self.assertRaises(OSError), DeploymentJournal.open(base, "different"):
                self.fail("unexpectedly acquired linked journal")
            path.unlink()
        (self.root / "external.json").hardlink_to(outside)
        with self.assertRaises(SnapshotError):
            read_receipt("external.json")
        self.assertEqual(outside.read_text(), '{"scope":"preserve"}')

    def test_receipt_refuses_existing_symlink_and_fifo_without_waiting(self):
        absent = self.parent / "absent"
        (self.root / "broken.json").symlink_to(absent)
        with self.assertRaises(FileExistsError), new_receipt("broken.json"):
            self.fail("unexpectedly created receipt")
        self.assertFalse(absent.exists())
        os.mkfifo(self.root / "pipe.json")
        with self.assertRaises(SnapshotError):
            read_receipt("pipe.json")

    def test_directory_permissions_and_symlinks_are_checked_at_open(self):
        self.root.chmod(0o755)
        with self.assertRaisesRegex(SnapshotError, "private"), DeploymentJournal.open("lane.json", "scope"):
            self.fail("unexpectedly acquired shared journal")
        alias = self.parent / "alias"
        alias.symlink_to(self.root, target_is_directory=True)
        with patch.dict(os.environ, {"LOGOS_SNAPSHOT_STATE_DIR": str(alias)}):
            with self.assertRaises(OSError), new_receipt("output.json"):
                self.fail("unexpectedly opened symlinked root")
        with patch.dict(os.environ, {"LOGOS_SNAPSHOT_STATE_DIR": "relative"}):
            with self.assertRaises(ValueError), new_receipt("output.json"):
                self.fail("unexpectedly used working directory")

    def test_partial_and_published_receipts_survive_writer_loss(self):
        pending = self.root / ".pending-capture.json"
        pending.write_text("partial")
        with new_receipt("capture.json") as output:
            output.write('{"done":true}')
        self.assertFalse(pending.exists())
        pending.hardlink_to(self.root / "capture.json")
        self.assertEqual(read_receipt("capture.json"), {"done": True})
        (self.parent / "unexpected").hardlink_to(pending)
        with self.assertRaises(SnapshotError):
            read_receipt("capture.json")

    def test_worker_bootstrap_creates_private_config_then_waits_for_activation(self):
        mount = self.parent / "worker-runtime"
        mount.mkdir()
        mount.chmod(0o777)
        private = mount / "private"
        config = private / "config.yml"
        gate = private / "activate"
        module = self.parent / "logos_worker_node"
        module.mkdir()
        (module / "__init__.py").touch()
        (module / "main.py").write_text("print('bridge entry point')", encoding="utf-8")
        env = {
            **os.environ,
            "TMPDIR": str(private),
            "LOGOS_WORKER_NODE_CONFIG": str(config),
            "PYTHONPATH": str(self.parent),
        }
        process = subprocess.Popen(
            [sys.executable, "-c", START_WORKER, '{"model":"fixture"}', str(gate)],
            cwd=self.parent,
            env=env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        try:
            deadline = time.monotonic() + 5
            while not config.exists() and time.monotonic() < deadline and process.poll() is None:
                time.sleep(0.01)
            self.assertTrue(config.exists())
            self.assertIsNone(process.poll())
            self.assertEqual(private.stat().st_uid, os.geteuid())
            self.assertEqual(stat.S_IMODE(private.stat().st_mode), 0o700)
            self.assertEqual(stat.S_IMODE(config.stat().st_mode), 0o600)
            gate.touch()
            stdout, stderr = process.communicate(timeout=5)
            self.assertEqual(process.returncode, 0, stderr)
            self.assertEqual(stdout.strip(), "bridge entry point")
        finally:
            if process.poll() is None:
                process.kill()
                process.communicate()

    def test_image_initializer_owns_private_posix_shared_memory(self):
        cfg = EngineConfig("snapshot-test", "gpu", "test/engine:v0.34.0", "test/model", "a" * 40, "cache")
        spec = source_pod(cfg)["spec"]
        init = spec["initContainers"][0]
        self.assertEqual(init["image"], spec["containers"][0]["image"])
        self.assertNotIn("resources", init)
        volume = next(m for m in spec["containers"][0]["volumeMounts"] if m["name"] == "shm")
        self.assertEqual(volume["mountPath"], "/dev/shm")
        target = self.parent / volume["subPath"]
        env = {**os.environ, "ENGINE_IPC_DIRECTORY": str(target)}
        result = subprocess.run([sys.executable, *init["command"][1:]], env=env, check=False, capture_output=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(target.stat().st_uid, os.geteuid())
        self.assertEqual(stat.S_IMODE(target.stat().st_mode), 0o700)
