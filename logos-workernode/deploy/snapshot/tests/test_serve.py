import copy
import json
import os
import shutil
import tempfile
import unittest
from dataclasses import replace
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from threading import Thread
from unittest.mock import Mock, call, patch

import serve
from logos_snapshot_cluster import SNAPSHOTS, SnapshotError
from logos_snapshot_resources import EngineConfig


class ServingTests(unittest.TestCase):
    def setUp(self):
        self.cluster = Mock(spec=serve.ServingCluster)
        self.cluster.run_id = "0" * 32
        self.cluster.create.side_effect = ["pod-1", "pod-2"]
        self.cfg = EngineConfig(
            "snapshot-test", "gpu", "test/engine@sha256:" + "1" * 64, "test/model", "a" * 40, "cache"
        )
        self.name = "logos-snapshot-" + self.cluster.run_id
        self.fingerprint = "d" * 64
        self.worker_image = "test/worker@sha256:" + "2" * 64
        self.receipt = dict(
            snapshot=self.name,
            uid="snapshot-1",
            source_uid="source-1",
            content="content-1",
            fingerprint=self.fingerprint,
        )
        self.snapshot = {
            "metadata": {"uid": "snapshot-1", "annotations": {serve.FINGERPRINT: self.fingerprint}},
            "status": {"boundSnapshotContentName": "content-1", "conditions": [{"type": "Ready", "status": "True"}]},
            "spec": {"source": {"podRef": {"uid": "source-1", "name": serve.POD, "containers": ["engine"]}}},
        }
        self.cluster.get.side_effect = lambda kind, _: self.snapshot if kind == SNAPSHOTS else {}

    def test_interrupted_capture_can_retry_without_overwriting_a_receipt(self):
        with (
            tempfile.TemporaryDirectory() as directory,
            patch.dict(os.environ, {"LOGOS_SNAPSHOT_STATE_DIR": directory}),
        ):
            path = Path(directory) / "receipt.json"
            with self.assertRaises(SnapshotError), serve.new_receipt(path) as output:
                output.write("{")
                raise SnapshotError("capture interrupted")
            self.assertFalse(path.exists())
            with serve.new_receipt(path) as output:
                json.dump(self.receipt, output)
            with self.assertRaises(FileExistsError), serve.new_receipt(path):
                self.fail("existing receipt accepted")
            self.assertEqual(json.loads(path.read_text()), self.receipt)

    def deploy(self):
        with patch.object(serve, "engine_identity", return_value=self.fingerprint):
            return serve.serve(
                self.cluster,
                self.cfg,
                self.fingerprint,
                self.receipt,
                self.worker_image,
                "worker-auth",
                "worker-state",
                17,
            )

    def test_static_profile_refuses_conflicting_parameters_and_untyped_overrides(self):
        for flag in (
            "--revision=other",
            "--tokenizer_revision=other",
            "--model=other",
            "--served-model-name=other",
            "--tensor-parallel-size=2",
            "-tp=2",
            "--pipeline-parallel-size=2",
            "--max-num-seqs=20",
            "--host=example",
            "--no-enable-sleep-mode",
            "--config=other",
            "--generation-config=other",
            "--kv-cache-memory-bytes=auto",
            "--gpu-memory-utilization=nan",
            "--max-model-len=0",
        ):
            with self.subTest(flag=flag), self.assertRaises(ValueError):
                serve.calibration_config(replace(self.cfg, engine_args=(flag,)))
        with self.assertRaisesRegex(ValueError, "only once"):
            serve.calibration_config(replace(self.cfg, engine_args=("--seed", "2", "--seed=3")))

    def test_restore_serves_only_after_controller_artifact_and_engine_checks(self):
        self.assertEqual(self.deploy()["mode"], "restore")
        self.cluster.delete_pod.assert_not_called()
        calls = self.cluster.method_calls
        self.assertLess(
            calls.index(call.wait_engine("pod-1", restored=True)),
            calls.index(call.check_engine("test/model", "pod-1", restored=True, container="worker")),
        )
        self.assertEqual(
            calls[-3:],
            [call.get(SNAPSHOTS, self.name), call.activate("pod-1"), call.wait("pods", serve.POD, ["Ready"])],
        )
        self.assertEqual(sum(c == call.get(SNAPSHOTS, self.name) for c in calls), 2)
        pod = self.cluster.create.call_args.args[0]
        self.assertEqual(pod["metadata"]["annotations"]["nvidia.com/restore-from"], self.name)
        engine, worker = pod["spec"]["containers"]
        self.assertEqual(engine["name"], "engine")
        self.assertFalse(any("secretKeyRef" in str(e) for e in engine["env"]))
        self.assertEqual(worker["readinessProbe"]["httpGet"], {"path": "/health/attached", "port": 8080})
        self.assertEqual(worker["args"][1], serve.ACTIVATE)
        config = json.loads(worker["args"][0])
        self.assertEqual(config["attached_engine_port"], 8000)
        self.assertEqual(config["static_lanes"][0]["model"], "test/model")
        self.assertEqual(config["attached_calibration_id"], 17)
        self.assertNotIn("nvidia.com/gpu", worker.get("resources", {}).get("limits", {}))
        self.assertFalse(pod["spec"]["automountServiceAccountToken"])
        self.assertTrue(worker["securityContext"]["runAsNonRoot"])
        self.assertTrue(worker["securityContext"]["readOnlyRootFilesystem"])
        self.assertIn({"name": "worker-tmp", "mountPath": serve.WORKER_RUNTIME}, worker["volumeMounts"])

    def test_stale_uid_changed_args_or_invalid_artifact_go_directly_to_normal_start(self):
        for key in ("uid", "source_uid", "content"):
            with self.subTest(key=key):
                self.setUp()
                self.receipt[key] = "changed"
                result = self.deploy()
                self.assertEqual(result["mode"], "cold")
                self.assertIn("differs", result["restore_error"])
                pod = self.cluster.create.call_args.args[0]
                self.assertNotIn("nvidia.com/restore-from", pod["metadata"]["annotations"])
                self.assertEqual(pod["spec"]["containers"][0]["command"], ["vllm", "serve"])
                self.cluster.delete_pod.assert_not_called()

    def test_snapshot_replacement_while_restoring_discards_unregistered_pod_before_cold_fallback(self):
        replacement = copy.deepcopy(self.snapshot)
        replacement["metadata"]["uid"] = "different"
        self.cluster.get.side_effect = [{}, self.snapshot, replacement]
        self.assertEqual(self.deploy()["mode"], "cold")
        calls = self.cluster.method_calls
        self.assertLess(calls.index(call.delete_pod()), calls.index(call.wait_engine("pod-2", restored=False)))
        self.cluster.activate.assert_called_once_with("pod-2")

    def test_stuck_deletion_never_creates_a_second_gpu_pod(self):
        self.cluster.wait_engine.side_effect = SnapshotError("restore incompatible")
        self.cluster.delete_pod.side_effect = SnapshotError("still occupied")
        with self.assertRaisesRegex(SnapshotError, "still occupied"):
            self.deploy()
        self.assertEqual(self.cluster.create.call_count, 1)
        self.cluster.activate.assert_not_called()

    def test_failing_cold_probe_does_not_activate_worker(self):
        self.cluster.check_engine.side_effect = SnapshotError("engine failed inference")
        with self.assertRaisesRegex(SnapshotError, "engine failed inference"):
            self.deploy()
        self.assertEqual(self.cluster.delete_pod.call_count, 2)
        self.cluster.activate.assert_not_called()

    def test_dedicated_pod_already_exists(self):
        self.cluster.get.side_effect = None
        self.cluster.get.return_value = {"metadata": {"uid": "other"}}
        with self.assertRaisesRegex(SnapshotError, "already exists"):
            self.deploy()
        self.cluster.create.assert_not_called()
        self.cluster.delete_pod.assert_not_called()

    def test_registration_failure_retains_the_activated_worker(self):
        self.cluster.wait.side_effect = SnapshotError("profile mismatch")
        with self.assertRaisesRegex(SnapshotError, "worker readiness failed; pod retained"):
            self.deploy()
        self.assertEqual(self.cluster.create.call_count, 1)
        self.cluster.delete_pod.assert_not_called()

    def test_capture_keeps_ready_bound_snapshot_and_releases_source(self):
        self.cluster.create.side_effect = ["source-1", "snapshot-1"]
        receipt = serve.capture(self.cluster, self.cfg, self.fingerprint)
        self.assertEqual(receipt, self.receipt)
        source, snapshot = (c.args[0] for c in self.cluster.create.call_args_list)
        self.assertEqual([c["name"] for c in source["spec"]["containers"]], ["engine"])
        self.assertEqual(snapshot["spec"]["source"]["podRef"], self.snapshot["spec"]["source"]["podRef"])
        self.cluster.delete_pod.assert_called_once()
        self.cluster.delete.assert_not_called()

    def test_rust_capture_checks_running_server_before_prepare_and_records_choice(self):
        cfg = replace(self.cfg, api_server="rust")
        self.cluster.create.side_effect = ["source-1", "snapshot-1"]
        receipt = serve.capture(self.cluster, cfg, self.fingerprint)
        self.assertEqual(receipt, {**self.receipt, "api_server": "rust"})
        calls = self.cluster.method_calls
        self.assertLess(
            calls.index(call.check_rust_server("source-1", container="engine")),
            calls.index(call.post(serve.POD, "/checkpoint/prepare?mode=wait", expected_uid="source-1")),
        )
        self.cluster.reset_mock()
        self.cluster.create.side_effect = ["source-2"]
        self.cluster.check_rust_server.side_effect = SnapshotError("wrong server")
        with self.assertRaisesRegex(SnapshotError, "wrong server"):
            serve.capture(self.cluster, cfg, self.fingerprint)
        self.cluster.post.assert_not_called()
        self.cluster.delete_pod.assert_called_once()

    def test_receipt_server_mismatch_refuses_gpu_allocation_in_both_directions(self):
        for requested, captured in (("rust", {}), ("python", {"api_server": "rust"})):
            self.cfg = replace(self.cfg, api_server=requested)
            self.receipt.update(captured)
            with self.assertRaisesRegex(SnapshotError, "configuration changed"):
                self.deploy()
            self.cluster.create.assert_not_called()

    def test_rust_restore_fallback_checks_fresh_server_before_activation(self):
        self.cfg = replace(self.cfg, api_server="rust")
        self.receipt["api_server"] = "rust"
        self.cluster.check_rust_server.side_effect = [SnapshotError("wrong server"), None]
        self.assertEqual(self.deploy()["mode"], "cold")
        calls = self.cluster.method_calls
        self.assertLess(
            calls.index(call.check_rust_server("pod-1", container="worker")), calls.index(call.delete_pod())
        )
        self.assertLess(
            calls.index(call.check_rust_server("pod-2", container="worker")), calls.index(call.activate("pod-2"))
        )
        for creation in self.cluster.create.call_args_list:
            pod = creation.args[0]
            engine, worker = pod["spec"]["containers"]
            env = {"VLLM_USE_RUST_FRONTEND": "1"}
            self.assertIn({"name": "VLLM_USE_RUST_FRONTEND", "value": "1"}, engine["env"])
            config = json.loads(worker["args"][0])["static_lanes"][0]["vllm_config"]
            self.assertEqual(config["env_overrides"], env)
            self.assertIn("--language-model-only", config["extra_args"])
        self.assertIn("--language-model-only", engine["args"])

    def test_rust_choice_rejects_an_engine_reporting_only_the_python_version(self):
        live = serve.ServingCluster("context", "namespace", 3)
        for body in (
            '{"version":"0.34.0"}',
            '{"version":"0.34.0","rust_frontend_version":"0.34.1"}',
            '{"version":"0.34.1","rust_frontend_version":"0.34.0"}',
            "[]",
            "invalid",
        ):
            with patch.object(live, "command", return_value=body), self.assertRaises(SnapshotError):
                live.check_rust_server("source-1", container="engine")
        with patch.object(
            live, "command", return_value='{"version":"0.34.0","rust_frontend_version":"0.34.0"}'
        ) as kube:
            live.check_rust_server("pod-1", container="worker")
        self.assertEqual(kube.call_args.args[-5:], ("http://127.0.0.1:8000/version", "3", "ready", "pod-1", "GET"))
        self.assertIsNone(kube.call_args.kwargs["data"])

    def test_failed_capture_removes_only_its_own_resources(self):
        self.cluster.wait.side_effect = [None, SnapshotError("capture failed")]
        with self.assertRaisesRegex(SnapshotError, "capture failed"):
            serve.capture(self.cluster, self.cfg, self.fingerprint)
        self.cluster.delete.assert_called_once_with(SNAPSHOTS, self.name)
        self.cluster.delete_pod.assert_called_once()

    def test_identity_binds_node_pvc_and_effective_engine_configuration(self):
        policy = {
            "spec": {"podSelector": {"matchLabels": {"app.kubernetes.io/name": serve.POD}}, "policyTypes": ["Ingress"]}
        }
        node = {
            "status": {
                "nodeInfo": {
                    "kernelVersion": "6.8",
                    "containerRuntimeVersion": "containerd://2.1",
                    "architecture": "amd64",
                }
            },
            "metadata": {
                "uid": "node-one",
                "labels": {
                    "nvidia.com/gpu.count": "1",
                    "nvidia.com/mig.capable": "false",
                    "nvidia.com/gpu.product": "example-gpu",
                    "nvidia.com/gpu.memory": "24000",
                    "nvidia.com/gpu.compute.major": "8",
                    "nvidia.com/gpu.compute.minor": "0",
                    "nvidia.com/cuda.driver-version.full": "580.105.08",
                    "nvidia.com/cuda.runtime-version.full": "13.1",
                },
            },
        }
        pvc = {"metadata": {"uid": "claim-one"}, "spec": {"volumeName": "pv-one"}}
        self.cluster.get.side_effect = lambda kind, _: {"networkpolicies": policy, "nodes": node, "pvc": pvc}[kind]
        original = serve.engine_identity(self.cluster, self.cfg)
        for cfg in [
            replace(self.cfg, revision="b" * 40),
            replace(self.cfg, image=self.worker_image),
            replace(self.cfg, engine_args=("--enforce-eager",)),
            replace(self.cfg, api_server="rust"),
        ]:
            self.assertNotEqual(original, serve.engine_identity(self.cluster, cfg))
        labels = node["metadata"]["labels"]
        for key in (
            "nvidia.com/gpu.product",
            "nvidia.com/cuda.driver-version.full",
            "nvidia.com/cuda.runtime-version.full",
        ):
            with patch.dict(labels, {key: "changed"}):
                self.assertNotEqual(original, serve.engine_identity(self.cluster, self.cfg))
            with patch.dict(labels, {key: ""}), self.assertRaisesRegex(SnapshotError, "Feature Discovery"):
                serve.engine_identity(self.cluster, self.cfg)
        with patch.dict(labels, {"nvidia.com/mig.capable": "true", "nvidia.com/mig.config": "all-disabled"}):
            with self.assertRaisesRegex(SnapshotError, "MIG"):
                serve.engine_identity(self.cluster, self.cfg)
            labels["nvidia.com/mig.config.state"] = "success"
            self.assertEqual(original, serve.engine_identity(self.cluster, self.cfg))
            labels["nvidia.com/mig.config"] = "all-enabled"
            with self.assertRaisesRegex(SnapshotError, "MIG"):
                serve.engine_identity(self.cluster, self.cfg)
        node["metadata"]["uid"] = "new-node"
        self.assertNotEqual(original, serve.engine_identity(self.cluster, self.cfg))
        node["metadata"]["uid"] = "node-one"
        pvc["metadata"]["uid"] = "new-claim"
        self.assertNotEqual(original, serve.engine_identity(self.cluster, self.cfg))
        policy["spec"]["ingress"] = [{}]
        with self.assertRaisesRegex(SnapshotError, "ingress NetworkPolicy"):
            serve.engine_identity(self.cluster, self.cfg)

    def test_hardware_change_refuses_use_of_an_old_calibration(self):
        self.receipt["fingerprint"] = "previous-hardware"
        with self.assertRaisesRegex(SnapshotError, "recalibrate"):
            self.deploy()
        self.cluster.create.assert_not_called()

    def test_reconciler_remembers_uid_before_registration_and_only_recovers_terminated_owned_lane(self):
        def run(state):
            return serve.reconcile(
                self.cluster,
                self.cfg,
                self.fingerprint,
                self.receipt,
                self.worker_image,
                "worker-auth",
                "worker-state",
                17,
                state,
            )

        with (
            tempfile.TemporaryDirectory() as folder,
            patch.dict(os.environ, {"LOGOS_SNAPSHOT_STATE_DIR": folder}),
            patch.object(serve, "engine_identity", return_value=self.fingerprint),
        ):
            state = Path(folder) / "lane.json"
            self.cluster.activate.side_effect = lambda uid: self.assertEqual(json.loads(state.read_text())["uid"], uid)
            self.assertEqual(run(state)["mode"], "restore")
            live = {
                "metadata": {"uid": "pod-1", "labels": {serve.RUN_LABEL: self.cluster.run_id}},
                "status": {"conditions": [{"type": "Ready", "status": "True"}]},
            }
            self.cluster.get.side_effect = lambda kind, _: self.snapshot if kind == SNAPSHOTS else live
            self.assertEqual(run(state)["status"], "ready")
            live["metadata"]["uid"] = "foreign"
            with self.assertRaisesRegex(SnapshotError, "no matching"):
                run(state)
            live["metadata"]["uid"] = "pod-1"
            live["status"]["conditions"][0]["status"] = "False"
            with self.assertRaisesRegex(SnapshotError, "no confirmed process exit"):
                run(state)
            self.cluster.retire_terminated.assert_not_called()
            live["status"]["containerStatuses"] = [{"name": "worker", "state": {"terminated": {"exitCode": 1}}}]
            self.cluster.get.side_effect = [live, {}, self.snapshot, self.snapshot]
            self.assertEqual(run(state)["uid"], "pod-2")
            self.cluster.retire_terminated.assert_called_once_with(self.cfg.namespace, live)

    def test_recovery_checks_exact_uid_and_observed_resource_version_on_delete(self):
        live = serve.ServingCluster("test", "snapshot-test", 2)
        pod = {"metadata": {"uid": "original", "resourceVersion": "167"}}
        with patch.object(live, "command") as command, patch.object(live, "get", return_value={}):
            live.retire_terminated("snapshot-test", pod)
        self.assertEqual(
            command.call_args.kwargs["data"]["preconditions"], {"uid": "original", "resourceVersion": "167"}
        )

    @unittest.skipUnless(shutil.which("kubectl"), "kubectl is required for the CLI wire-format check")
    def test_real_kubectl_sends_delete_options_with_namespace_uid_and_resource_version(self):
        requests = []

        class Receiver(BaseHTTPRequestHandler):
            def do_DELETE(self):
                if self.headers.get("Transfer-Encoding") == "chunked":
                    chunks = []
                    while length := int(self.rfile.readline().strip(), 16):
                        chunks.append(self.rfile.read(length))
                        self.rfile.readline()
                    self.rfile.readline()
                    body = b"".join(chunks)
                else:
                    body = self.rfile.read(int(self.headers["Content-Length"]))
                requests.append((self.path, json.loads(body)))
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.end_headers()
                self.wfile.write(b'{"kind":"Status","apiVersion":"v1","status":"Success"}')

            def log_message(self, *_):
                pass

        with HTTPServer(("127.0.0.1", 0), Receiver) as server, tempfile.TemporaryDirectory() as folder:
            thread = Thread(target=server.serve_forever, daemon=True)
            thread.start()
            config = Path(folder) / "kubeconfig.json"
            config.write_text(
                json.dumps(
                    {
                        "kind": "Config",
                        "apiVersion": "v1",
                        "current-context": "test",
                        "clusters": [
                            {"name": "loopback", "cluster": {"server": f"http://127.0.0.1:{server.server_port}"}}
                        ],
                        "contexts": [{"name": "test", "context": {"cluster": "loopback", "user": "test"}}],
                        "users": [{"name": "test", "user": {}}],
                    }
                )
            )
            try:
                cluster = serve.ServingCluster("test", "snapshot-test", 5)
                with patch.dict(os.environ, {"KUBECONFIG": str(config)}), patch.object(cluster, "get", return_value={}):
                    cluster.retire_terminated(
                        "snapshot-test", {"metadata": {"uid": "pod-uid", "resourceVersion": "17"}}
                    )
            finally:
                server.shutdown()
                thread.join()
        self.assertEqual(
            requests,
            [
                (
                    "/api/v1/namespaces/snapshot-test/pods/logos-snapshot-lane",
                    {
                        "apiVersion": "v1",
                        "kind": "DeleteOptions",
                        "preconditions": {"uid": "pod-uid", "resourceVersion": "17"},
                    },
                )
            ],
        )

    def test_delete_waits_for_confirmed_absence(self):
        live = serve.ServingCluster("test", "snapshot-test", 2)
        with (
            patch.object(live, "delete") as delete,
            patch.object(live, "get", return_value={"metadata": {"uid": "other"}}),
        ):
            with self.assertRaisesRegex(SnapshotError, "still occupied"):
                live.delete_pod()
            delete.assert_called_once_with("pods", serve.POD)

    def test_engine_must_answer_for_exactly_one_token_and_expected_model(self):
        live = serve.ServingCluster("test", "snapshot-test", 2)
        for result in [
            {"model": "other", "choices": [1], "usage": {"completion_tokens": 1}},
            {"model": "test/model", "choices": [1], "usage": {"completion_tokens": 0}},
        ]:
            with patch.object(live, "post", return_value=result), self.assertRaises(SnapshotError):
                live.check_engine("test/model", "pod-1")


if __name__ == "__main__":
    unittest.main()
