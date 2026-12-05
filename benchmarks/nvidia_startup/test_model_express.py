import json
import unittest

from model_express import MODEL_EXPRESS_IMAGE_CHECK, configure_model_express, model_express_peer_loaded
from snapshot_resources import PilotConfig, source_pod

IMAGE = "registry.example/pilot@sha256:" + "f" * 64
SERVER = "mx.pilot.svc:8001"
START = "[Worker 0] MxModelLoader starting (model=example/small, p2p_enabled=True, p2p_role=main)"
WIRE = "[Worker 0] [TIMING] RDMA transfer complete: 12 tensors, 0.78 GB, 0.123s, 50.7 Gbps"
DONE = "[Worker 0] MxModelLoader.load_model() COMPLETE in 1.0s"


class ModelExpressTests(unittest.TestCase):
    def setUp(self):
        config = PilotConfig("pilot", "gpu-test", "example/engine:0.34.0", "example/small", "a" * 40, "cache")
        self.baseline = source_pod(config)

    def test_pod_reuses_model_revision_and_cache_and_requests_rdma(self):
        peer = configure_model_express(self.baseline, image=IMAGE, server_address=SERVER, rdma_resource="rdma/ib")
        baseline = self.baseline["spec"]["containers"][0]
        engine = peer["spec"]["containers"][0]
        self.assertEqual(engine["args"], [*baseline["args"], "--load-format", "modelexpress"])
        self.assertEqual(engine["volumeMounts"], baseline["volumeMounts"])
        self.assertEqual(engine["image"], IMAGE)
        self.assertNotEqual(baseline["image"], IMAGE)
        self.assertNotIn("nvidia.com/restore-from", peer["metadata"].get("annotations", {}))
        self.assertIn("IPC_LOCK", engine["securityContext"]["capabilities"]["add"])
        self.assertEqual(engine["resources"]["limits"], {"nvidia.com/gpu": "1", "rdma/ib": "1"})
        self.assertEqual(engine["resources"]["requests"]["rdma/ib"], "1")
        values = {row["name"]: row for row in engine["env"]}
        self.assertEqual(values["MX_SERVER_ADDRESS"]["value"], SERVER)
        self.assertEqual(values["MX_P2P_METADATA"]["value"], "1")
        self.assertEqual(values["UCX_TLS"]["value"], "rc,cuda_copy")
        self.assertEqual(values["NIXL_UCX_TLS"]["value"], values["UCX_TLS"]["value"])
        self.assertEqual(values["MX_MODEL_REVISION"]["value"], "a" * 40)
        domain = values["MX_P2P_TOPOLOGY_DOMAIN"]["value"]
        self.assertRegex(json.loads(values["MX_P2P_TOPOLOGY"]["value"])[domain], r"^[0-9a-f]{64}$")
        altered = configure_model_express(self.baseline, image=IMAGE.replace("f" * 64, "e" * 64), server_address=SERVER)
        other_values = {row["name"]: row for row in altered["spec"]["containers"][0]["env"]}
        self.assertNotEqual(values["MX_P2P_TOPOLOGY"], other_values["MX_P2P_TOPOLOGY"])
        self.assertEqual(values["MX_P2P_TOPOLOGY_ENFORCEMENT"]["value"], "required")
        self.assertEqual(values["MX_WORKER_HOST"]["valueFrom"]["fieldRef"]["fieldPath"], "status.podIP")
        self.assertEqual(values["MX_ARTIFACT_TRANSFER"]["value"], "0")
        self.assertEqual(values["POD_IP"]["valueFrom"]["fieldRef"]["fieldPath"], "status.podIP")

    def test_fixed_image_and_grpc_endpoint_are_required(self):
        cases = [
            {"image": "example/mx:latest"},
            {"server_address": "example"},
            {"server_address": "http://example:8001"},
            {"server_address": "example:123456"},
            {"rdma_resource": "nvidia.com/gpu"},
        ]
        for case in cases:
            with self.subTest(case=case), self.assertRaises(ValueError):
                configure_model_express(self.baseline, **({"image": IMAGE, "server_address": SERVER} | case))

    def test_positive_transfer_requires_completed_rank_zero_main_load(self):
        logs = "\n".join(f"(EngineCore pid=150) INFO {line}" for line in (START, WIRE, DONE))
        self.assertTrue(model_express_peer_loaded(logs))
        for lines in (
            (START, DONE),
            ("NVIDIA GPU(s) were detected, but UCX CUDA support was not found!", START, WIRE, DONE),
            (START, WIRE, DONE, "IB device(s) were detected, but accelerated IB support was not found!"),
            (START, WIRE),
            (START, WIRE.replace("12 tensors", "0 tensors"), DONE),
            (START, WIRE.replace("[Worker 0]", "[Worker 1]"), DONE),
            (START, WIRE, "[Worker 0] Strategy rdma failed, trying next: example", DONE),
            (START, WIRE, "[Worker 0] Trying strategy: default", DONE),
            (START.replace("p2p_role=main", "p2p_role=draft"), WIRE, DONE),
            (START, WIRE, DONE, START, DONE),
        ):
            with self.subTest(lines=lines):
                self.assertFalse(model_express_peer_loaded("\n".join(lines)))

    def test_in_container_check_is_valid_python(self):
        self.assertEqual(MODEL_EXPRESS_IMAGE_CHECK[:2], ("python3", "-c"))
        compile(MODEL_EXPRESS_IMAGE_CHECK[2], "<pilot-image-check>", "exec")


if __name__ == "__main__":
    unittest.main()
