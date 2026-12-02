import unittest
from dataclasses import replace

from snapshot_resources import ENGINE_CONTAINER, ENGINE_PORT, PilotConfig, pod_snapshot, restore_pod, source_pod


class SnapshotResourcesTest(unittest.TestCase):
    def setUp(self):
        self.config = PilotConfig(
            namespace="startup-pilot",
            node_name="gpu-test.example",
            image="registry.example/serving:v0.34.0",
            model="Example/SyntheticModel",
            revision="b" * 40,
            cache_claim="model-cache",
        )

    def test_isolated_source_and_destination_share_the_engine_environment(self):
        source = source_pod(self.config)
        destination = restore_pod(self.config)
        source_engine, destination_engine = (pod["spec"]["containers"][0] for pod in (source, destination))
        for pod in (source, destination):
            self.assertEqual(pod["metadata"]["namespace"], self.config.namespace)
            spec = pod["spec"]
            self.assertEqual(spec["restartPolicy"], "Never")
            self.assertFalse(spec["automountServiceAccountToken"])
            term = spec["affinity"]["nodeAffinity"]["requiredDuringSchedulingIgnoredDuringExecution"][
                "nodeSelectorTerms"
            ]
            self.assertEqual(
                term, [{"matchFields": [{"key": "metadata.name", "operator": "In", "values": [self.config.node_name]}]}]
            )
        self.assertEqual(source["spec"]["volumes"], destination["spec"]["volumes"])
        for key in ("name", "image", "resources", "securityContext", "volumeMounts", "env"):
            self.assertEqual(source_engine[key], destination_engine[key])
        self.assertEqual(source_engine["resources"]["limits"]["nvidia.com/gpu"], "1")
        self.assertIn(
            {"name": "snapshot-control", "mountPath": "/snapshot-control", "subPath": ENGINE_CONTAINER},
            source_engine["volumeMounts"],
        )
        self.assertEqual(
            source_engine["securityContext"]["seccompProfile"]["localhostProfile"], "profiles/block-iouring.json"
        )
        self.assertEqual(source_engine["args"][0], self.config.model)
        for flag in ("--revision", "--tokenizer-revision"):
            self.assertEqual(source_engine["args"][source_engine["args"].index(flag) + 1], self.config.revision)
        self.assertIn("--enable-sleep-mode", source_engine["args"])
        self.assertIn({"name": "VLLM_SERVER_DEV_MODE", "value": "1"}, source_engine["env"])
        self.assertEqual(destination_engine["command"], ["sleep", "infinity"])
        self.assertNotIn("args", destination_engine)

    def test_capture_gates_on_native_checkpoint_readiness_and_binds_the_source_uid(self):
        source = source_pod(self.config)
        snapshot = pod_snapshot(self.config, "source-incarnation")
        self.assertEqual(snapshot["apiVersion"], "nvidia.com/v1alpha1")
        self.assertEqual(
            snapshot["spec"]["source"]["podRef"],
            {
                "name": source["metadata"]["name"],
                "uid": "source-incarnation",
                "containers": [ENGINE_CONTAINER],
            },
        )
        engine = snapshot["spec"]["containers"][0]
        self.assertEqual(
            engine["checkpointReadinessProbe"]["httpGet"], {"path": "/checkpoint/status", "port": ENGINE_PORT}
        )
        self.assertEqual(
            engine["lifecycle"]["postRestore"]["httpPost"], {"path": "/checkpoint/restore", "port": ENGINE_PORT}
        )
        self.assertEqual(source["spec"]["containers"][0]["readinessProbe"]["httpGet"]["path"], "/v1/models")
        restored = restore_pod(self.config)
        self.assertEqual(restored["metadata"]["annotations"], {"nvidia.com/restore-from": snapshot["metadata"]["name"]})
        self.assertEqual(restored["spec"]["readinessGates"], [{"conditionType": "nvidia.com/Restored"}])
        with self.assertRaises(ValueError):
            pod_snapshot(self.config, "")

    def test_pin_model_and_image_and_require_a_dedicated_namespace(self):
        replace(self.config, image="registry.example:5000/engine@sha256:" + "a" * 64)
        for update in (
            {"image": "registry.example:5000/engine"},
            {"image": "registry.example/engine:latest"},
            {"image": "registry.example/engine@sha256:abc"},
            {"revision": "main"},
            {"namespace": "default"},
            {"namespace": "kube-system"},
        ):
            with self.subTest(update=update), self.assertRaises(ValueError):
                replace(self.config, **update)


if __name__ == "__main__":
    unittest.main()
