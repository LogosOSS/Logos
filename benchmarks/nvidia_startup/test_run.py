import argparse
import json
import unittest
from unittest.mock import Mock, patch

import run
from snapshot_resources import RUN_LABEL, PilotConfig


class StartupMeasurementTests(unittest.TestCase):
    def setUp(self):
        self.cluster = Mock(spec=run.Cluster)
        self.cluster.create.return_value = "source-uid"
        self.cfg = PilotConfig("startup-test", "test-node", "vllm/vllm-openai:v0.34.0", "test/model", "a" * 40, "cache")
        self.args = argparse.Namespace(model_express_image=None, model_express_server=None, rdma_resource=None)
        self.result = {}

    def test_times_only_ready_pods_that_completed_a_request(self):
        run.measure(self.cluster, self.cfg, self.args, self.result)
        self.assertIn("restore_to_response_s", self.result)
        self.assertNotIn("fallback", self.result)
        self.assertEqual(self.cluster.first_token.call_count, 3)
        self.cluster.wait.assert_any_call("pods", "restored", ["Ready", "nvidia.com/Restored"])
        snapshot = self.cluster.create.call_args_list[2].args[0]
        self.assertEqual(snapshot["spec"]["source"]["podRef"]["uid"], "source-uid")

    def test_failed_restore_releases_gpu_and_falls_back_to_normal_start(self):
        def probe(name, _model):
            if name == "restored":
                raise run.PilotError("no response")

        self.cluster.first_token.side_effect = probe
        with self.assertRaisesRegex(run.PilotError, "snapshot restore failed"):
            run.measure(self.cluster, self.cfg, self.args, self.result)
        self.assertEqual(self.result["fallback"], "normal")
        self.assertIn("failed_restore_to_recovered_response_s", self.result)
        self.assertNotIn("restore_to_response_s", self.result)
        self.assertEqual(
            [call.args[1] for call in self.cluster.delete.call_args_list], ["source", "restored", "source"]
        )

    def test_peer_fallback_failure_allows_normal_restart_and_retains_errors(self):
        self.args.model_express_image = "registry.test/mx@sha256:" + "0" * 64
        self.args.model_express_server = "peer.test:8001"
        self.cluster.first_token.side_effect = [None, None, run.PilotError("failed restore"), None, None]
        self.cluster.command.return_value = ""
        with self.assertRaisesRegex(run.PilotError, "snapshot restore failed"):
            run.measure(self.cluster, self.cfg, self.args, self.result)
        self.assertFalse(self.result["model_express_peer_verified"])
        self.assertEqual(self.result["fallback"], "normal")
        self.assertIn("model_express_error", self.result)

    def test_restore_failure_condition_is_terminal_and_does_not_wait_for_timeout(self):
        cluster = run.Cluster("test-context", "startup-test", 60)
        conditions = [{"type": "nvidia.com/Restored", "status": "False", "reason": "RestoreIncompatible"}]
        observed = {"metadata": {"labels": {RUN_LABEL: cluster.run_id}}, "status": {"conditions": conditions}}
        with patch.object(cluster, "command", return_value=json.dumps(observed)) as kube:
            with self.assertRaisesRegex(run.PilotError, "RestoreIncompatible"):
                cluster.wait("pods", "restored", ["Ready", "nvidia.com/Restored"])
            kube.assert_called_once()

    def test_probe_rejects_empty_response_and_cleanup_only_selects_owned_resources(self):
        cluster = run.Cluster("test-context", "startup-test", 24)
        with patch.object(
            cluster, "command", return_value='{"choices": [], "usage": {"completion_tokens": 0}}'
        ) as kube:
            with self.assertRaises(run.PilotError):
                cluster.first_token("source", "test/model")
            self.assertIn("http://127.0.0.1:8000/v1/completions", kube.call_args.args)
            cluster.delete("pods", "source")
            self.assertIn("metadata.name=source", kube.call_args.args)
            self.assertIn(f"{RUN_LABEL}={cluster.run_id}", kube.call_args.args)


if __name__ == "__main__":
    unittest.main()
