import copy
import json
import os
import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

import serve
from logos_snapshot_cluster import RUN_LABEL, SnapshotError
from logos_snapshot_resources import EngineConfig
from snapshot_journal import DeploymentJournal


class JournalTests(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.enterContext(patch.dict(os.environ, {"LOGOS_SNAPSHOT_STATE_DIR": folder.name}))
        self.state = Path(folder.name) / "lane.json"
        cfg = EngineConfig("snapshot-test", "gpu", "test/engine@sha256:" + "1" * 64, "test/model", "a" * 40, "cache")
        self.cluster = Mock(spec=serve.ServingCluster)
        self.cluster.run_id = "1" * 32
        self.pod = {}
        self.activations = []
        self.crash = "create"
        self.cluster.get.side_effect = lambda kind, _: self.pod
        self.cluster.create.side_effect = self.create
        self.cluster.activate.side_effect = self.activate
        self.cluster.activated.side_effect = lambda uid: uid in self.activations
        self.args = (
            self.cluster,
            cfg,
            "digest",
            {"snapshot": "capture", "fingerprint": "digest"},
            "test/worker@sha256:" + "2" * 64,
            "secret",
            "worker-state",
            17,
            self.state,
        )
        self.snapshot = self.enterContext(patch.object(serve, "verify_snapshot", return_value="capture"))
        self.enterContext(patch.object(serve, "engine_identity", return_value="digest"))

    def write_phase(self):
        return json.loads(self.state.read_text())["phase"]

    def create(self, manifest):
        assert self.write_phase() == "creating"
        self.pod = copy.deepcopy(manifest)
        self.pod["metadata"].update(uid="pod-1", resourceVersion="3")
        self.pod["metadata"]["labels"][RUN_LABEL] = self.cluster.run_id
        self.pod["spec"]["containers"][0]["terminationMessagePath"] = "/dev/termination-log"
        self.pod["spec"]["tolerations"].append({"key": "node.kubernetes.io/not-ready", "effect": "NoExecute"})
        if self.crash == "create":
            raise SystemExit
        return "pod-1"

    def activate(self, uid):
        assert self.write_phase() == "activating"
        if self.crash == "before-touch":
            raise SystemExit
        self.activations.append(uid)
        if self.crash == "after-touch":
            raise SystemExit

    def restart(self):
        self.cluster.run_id = "2" * 32
        self.crash = None
        return serve.reconcile(*self.args)

    def test_create_response_loss_recovers_only_the_original_manifest(self):
        with self.assertRaises(SystemExit):
            serve.reconcile(*self.args)
        self.assertIsNone(json.loads(self.state.read_text())["uid"])
        self.assertEqual(self.restart()["mode"], "restore")
        self.cluster.create.assert_called_once()
        self.cluster.wait_engine.assert_called_once_with("pod-1", restored=True)
        self.cluster.check_engine.assert_called_once_with("test/model", "pod-1", restored=True, container="worker")
        self.assertEqual(self.snapshot.call_count, 3)
        self.assertEqual(self.activations, ["pod-1"])

    def test_nonce_and_persisted_spec_both_required_before_adoption(self):
        with self.assertRaises(SystemExit):
            serve.reconcile(*self.args)
        self.pod["metadata"]["labels"][RUN_LABEL] = "foreign"
        with self.assertRaisesRegex(SnapshotError, "no matching"):
            self.restart()
        self.pod["metadata"]["labels"][RUN_LABEL] = "1" * 32
        self.pod["spec"]["containers"][1]["args"] = ["different worker configuration"]
        with self.assertRaisesRegex(SnapshotError, "immutable"):
            self.restart()
        self.cluster.activate.assert_not_called()
        self.cluster.retire_terminated.assert_not_called()

    def test_cold_create_crash_recovers_without_using_broken_artifact(self):
        self.snapshot.side_effect = SnapshotError("artifact was replaced")
        with self.assertRaises(SystemExit):
            serve.reconcile(*self.args)
        self.assertEqual(self.restart()["mode"], "cold")
        self.cluster.create.assert_called_once()
        self.cluster.wait_engine.assert_called_once_with("pod-1", restored=False)
        self.snapshot.assert_called_once()

    def test_unopened_gate_requires_new_canary_before_releasing_bridge(self):
        self.crash = "before-touch"
        with self.assertRaises(SystemExit):
            serve.reconcile(*self.args)
        self.assertEqual(self.restart()["mode"], "restore")
        self.assertEqual(self.cluster.check_engine.call_count, 2)
        self.assertEqual(self.activations, ["pod-1"])

    def test_ambiguous_activation_does_not_probe_or_delete_live_engine(self):
        self.crash = "after-touch"
        with self.assertRaises(SystemExit):
            serve.reconcile(*self.args)
        with self.assertRaisesRegex(SnapshotError, "no confirmed process exit"):
            self.restart()
        self.assertEqual(self.write_phase(), "active")
        self.assertEqual(self.activations, ["pod-1"])
        self.cluster.check_engine.assert_called_once()
        self.cluster.retire_terminated.assert_not_called()

    def test_second_supervisor_cannot_overwrite_an_inflight_operation(self):
        with DeploymentJournal.open(self.state, "scope"):
            with self.assertRaisesRegex(SnapshotError, "another operation"):
                serve.reconcile(*self.args)
        self.cluster.create.assert_not_called()


if __name__ == "__main__":
    unittest.main()
