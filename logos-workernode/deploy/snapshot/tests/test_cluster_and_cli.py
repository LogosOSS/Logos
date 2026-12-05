import contextlib
import io
import json
import os
import subprocess
import sys
import tempfile
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from threading import Thread
from unittest.mock import patch

import serve
from logos_snapshot_cluster import RUN_LABEL, SnapshotError


class ServingClusterTests(unittest.TestCase):
    def setUp(self):
        self.cluster = serve.ServingCluster("test-context", "test-namespace", 3)
        self.pod = {"metadata": {"uid": "pod-uid", "resourceVersion": "23", "labels": {RUN_LABEL: self.cluster.run_id}}}

    def test_create_and_get_distinguish_new_incarnation_from_absence(self):
        manifest = {"metadata": {"name": serve.POD}}
        with patch.object(
            self.cluster, "command", side_effect=[json.dumps(self.pod), json.dumps(self.pod), ""]
        ) as kube:
            self.assertEqual(self.cluster.create(manifest), "pod-uid")
            self.assertEqual(kube.call_args.kwargs["data"]["metadata"]["labels"][RUN_LABEL], self.cluster.run_id)
            self.assertEqual(self.cluster.get("pods", serve.POD), self.pod)
            self.assertEqual(self.cluster.get("pods", serve.POD), {})

    def test_uid_guarded_local_version_check_sends_get_and_preserves_checkpoint_post(self):
        requests = []

        class Engine(BaseHTTPRequestHandler):
            def do_GET(self):
                requests.append((self.command, self.path, self.headers.get("Content-Length")))
                self.send_response(200)
                self.end_headers()
                self.wfile.write(b'{"version":"0.34.0","rust_frontend_version":"0.34.0"}')

            def do_POST(self):
                requests.append((self.command, self.path, self.rfile.read(int(self.headers["Content-Length"]))))
                self.send_response(200)
                self.end_headers()

            def log_message(self, fmt, *args):
                pass

        def in_pod(*args, data):
            result = subprocess.run(
                [sys.executable, *args[args.index("--") + 2 :]],
                input=json.dumps(data) if data is not None else None,
                capture_output=True,
                text=True,
                timeout=5,
            )
            if result.returncode:
                raise SnapshotError(result.stderr)
            return result.stdout

        with HTTPServer(("127.0.0.1", 0), Engine) as server:
            worker = Thread(target=server.serve_forever)
            worker.start()
            try:
                with (
                    patch("logos_snapshot_cluster.ENGINE_PORT", server.server_port),
                    patch.dict(os.environ, {"LOGOS_SNAPSHOT_POD_UID": "pod-uid"}),
                    patch.object(self.cluster, "command", side_effect=in_pod),
                ):
                    self.cluster.check_rust_server("pod-uid", container="worker")
                    self.cluster.post(serve.POD, "/checkpoint/prepare?mode=wait", expected_uid="pod-uid")
                    with self.assertRaisesRegex(SnapshotError, "pod changed"):
                        self.cluster.check_rust_server("old-pod", container="worker")
            finally:
                server.shutdown()
                worker.join()
        self.assertEqual(requests, [("GET", "/version", None), ("POST", "/checkpoint/prepare?mode=wait", b"{}")])

    def test_restored_engine_waits_for_both_controller_success_and_its_own_container(self):
        waiting = {**self.pod, "status": {"containerStatuses": [{"name": "worker", "ready": True}]}}
        ready = {**self.pod, "status": {"containerStatuses": [{"name": "engine", "ready": True}]}}
        with (
            patch.object(self.cluster, "wait") as controller,
            patch.object(self.cluster, "get", side_effect=[waiting, ready]),
            patch("serve.time.sleep") as sleep,
        ):
            self.cluster.wait_engine("pod-uid", restored=True)
            controller.assert_called_once_with("pods", serve.POD, ["nvidia.com/Restored"])
            sleep.assert_called_once()
        for pod in ({}, {**self.pod, "status": {"phase": "Failed"}}):
            with patch.object(self.cluster, "get", return_value=pod), self.assertRaises(SnapshotError):
                self.cluster.wait_engine("pod-uid", restored=False)
        with patch("serve.time.monotonic", side_effect=[0, 4]), self.assertRaisesRegex(SnapshotError, "timed out"):
            self.cluster.wait_engine("pod-uid", restored=False)

    def test_pending_cleanup_needs_both_run_and_uid_and_never_touches_a_replacement(self):
        with patch.object(self.cluster, "retire_terminated") as retire:
            for pod in ({"metadata": {"uid": "other"}}, {"metadata": {"uid": "pod-uid", "labels": {}}}):
                with patch.object(self.cluster, "get", return_value=pod), self.assertRaises(SnapshotError):
                    self.cluster.discard_pending("test-namespace", "pod-uid")
            with patch.object(self.cluster, "get", return_value={}):
                self.cluster.discard_pending("test-namespace", "pod-uid")
            retire.assert_not_called()
            with patch.object(self.cluster, "get", return_value=self.pod):
                self.cluster.discard_pending("test-namespace", "pod-uid")
            retire.assert_called_once_with("test-namespace", self.pod)
        with (
            patch.object(self.cluster, "command"),
            patch.object(self.cluster, "get", return_value={"metadata": {"uid": "other"}}),
        ):
            with self.assertRaisesRegex(SnapshotError, "different pod"):
                self.cluster.retire_terminated("test-namespace", self.pod)

    def test_worker_activation_command_checks_the_uid_in_the_target_container(self):
        def in_worker(*args):
            self.assertEqual(args[:5], ("exec", serve.POD, "-c", "worker", "--"))
            result = subprocess.run([sys.executable, *args[6:]], capture_output=True, text=True, check=False)
            if result.returncode:
                raise SnapshotError(result.stderr)
            return result.stdout

        with (
            tempfile.TemporaryDirectory() as folder,
            patch.object(serve, "ACTIVATE", str(Path(folder) / "activate")),
            patch.dict(os.environ, {"LOGOS_SNAPSHOT_POD_UID": "pod-uid"}),
            patch.object(self.cluster, "get", return_value=self.pod),
            patch.object(self.cluster, "command", side_effect=in_worker),
        ):
            self.assertFalse(self.cluster.activated("pod-uid"))
            with self.assertRaisesRegex(SnapshotError, "changed"):
                self.cluster.activate("other")
            with self.assertRaisesRegex(SnapshotError, "pod changed"):
                self.cluster.activated("other")
            self.cluster.activate("pod-uid")
            self.assertTrue(self.cluster.activated("pod-uid"))

    def test_controller_timeout_replacement_and_failed_conditions_leave_no_false_success(self):
        with patch.object(self.cluster, "command", return_value=json.dumps(self.pod)):
            with (
                patch("logos_snapshot_cluster.time.monotonic", side_effect=[0, 1, 2, 4]),
                patch("logos_snapshot_cluster.time.sleep"),
            ):
                with self.assertRaisesRegex(SnapshotError, "timed out"):
                    self.cluster.wait("pods", serve.POD, ["Ready"])
        for pod in (
            {"metadata": {"uid": "other"}},
            {**self.pod, "status": {"conditions": [{"type": "Failed", "status": "True"}]}},
        ):
            with patch.object(self.cluster, "command", return_value=json.dumps(pod)), self.assertRaises(SnapshotError):
                self.cluster.wait("pods", serve.POD, ["Ready"])
        with patch.object(
            self.cluster,
            "command",
            return_value=json.dumps({**self.pod, "status": {"conditions": [{"type": "Ready", "status": "True"}]}}),
        ):
            self.cluster.wait("pods", serve.POD, ["Ready"])


class OperatorCommandTests(unittest.TestCase):
    def setUp(self):
        self.engine = [
            "--context",
            "test",
            "--namespace",
            "test-ns",
            "--node",
            "gpu",
            "--image",
            "example/engine@sha256:" + "1" * 64,
            "--model",
            "example/model",
            "--revision",
            "a" * 40,
            "--cache-claim",
            "cache",
        ]
        self.worker = [
            "--worker-image",
            "example/worker@sha256:" + "2" * 64,
            "--worker-secret",
            "auth",
            "--state-claim",
            "state",
            "--calibration-id",
            "17",
        ]

    def test_export_is_offline_and_starts_a_normal_calibration_worker(self):
        output = io.StringIO()
        with contextlib.redirect_stdout(output), patch.object(serve, "ServingCluster") as cluster:
            self.assertEqual(serve.main(["calibration-config", *self.engine]), 0)
            cluster.assert_not_called()
        config = json.loads(output.getvalue())
        self.assertNotIn("attached_engine_port", config)
        self.assertEqual(config["logos"]["capabilities_models"][0]["model"], "example/model")
        defaults = config["engines"]["vllm"]["model_overrides"]["example/model"]
        self.assertNotIn("env_overrides", defaults)
        for server in ("python", "rust"):
            output = io.StringIO()
            with contextlib.redirect_stdout(output):
                self.assertEqual(serve.main(["calibration-config", *self.engine, "--api-server", server]), 0)
            plan = json.loads(output.getvalue())["engines"]["vllm"]["model_overrides"]["example/model"]
            if server == "python":
                self.assertEqual(plan, defaults)
            else:
                self.assertEqual(plan["env_overrides"], {"VLLM_USE_RUST_FRONTEND": "1"})
                self.assertEqual(plan["extra_args"], [*defaults["extra_args"], "--language-model-only"])

    def test_capture_receipt_is_read_by_both_serving_entry_points(self):
        receipt = {"uid": "example-uid", "fingerprint": "example"}
        output = io.StringIO()
        with (
            tempfile.TemporaryDirectory() as folder,
            patch.dict(os.environ, {"LOGOS_SNAPSHOT_STATE_DIR": folder}),
            contextlib.redirect_stdout(output),
            patch.object(serve, "ServingCluster"),
            patch.object(serve, "engine_identity", return_value="example"),
            patch.object(serve, "capture", return_value=receipt) as capture,
        ):
            argv = [*self.engine, "--receipt", "capture.json"]
            self.assertEqual(serve.main(["capture", *argv]), 0)
            capture.assert_called_once()
            for operation, extra in (("serve", []), ("reconcile", ["--state-file", "state.json"])):
                with patch.object(serve, operation, return_value={"mode": "restore"}) as start:
                    self.assertEqual(serve.main([operation, *argv, *self.worker, *extra]), 0)
                    self.assertEqual(start.call_args.args[3], receipt)
                    self.assertEqual(start.call_args.args[-1], 17)
            Path(folder, "capture.json").write_text("[]")
            with contextlib.redirect_stderr(io.StringIO()), patch.object(serve, "serve") as start:
                self.assertEqual(serve.main(["serve", *argv, *self.worker]), 1)
                start.assert_not_called()

    def test_start_rejects_missing_or_conflicting_deployment_inputs(self):
        for operation, extra in (
            ("capture", []),
            ("capture", ["--receipt", "capture.json", "--timeout", "0"]),
            ("serve", ["--receipt", "capture.json"]),
            ("serve", ["--receipt", "capture.json", *self.worker, "--calibration-id", "0"]),
            ("serve", ["--receipt", "capture.json", *self.worker, "--state-claim", "cache"]),
            ("reconcile", ["--receipt", "capture.json", "--state-file", "capture.json", *self.worker]),
        ):
            with (
                self.subTest(operation=operation, extra=extra),
                contextlib.redirect_stderr(io.StringIO()),
                self.assertRaises(SystemExit),
            ):
                serve.arguments([operation, *self.engine, *extra])
