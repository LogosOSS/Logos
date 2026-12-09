"""Capture or start one persistent, statically attached Logos lane on a dedicated Snapshot node."""

import argparse
import hashlib
import json
import re
import sys
import time

from logos_snapshot_cluster import RUN_LABEL, SNAPSHOTS, Cluster, SnapshotError
from logos_snapshot_resources import ENGINE_PORT, EngineConfig, pod_snapshot, restore_pod, source_pod
from serving_profile import RUST_SERVER_ENV, calibration_config, engine_arguments
from snapshot_journal import SCOPE_ANNOTATION, DeploymentJournal, new_receipt, read_receipt, state_name

POD = "logos-snapshot-lane"
FINGERPRINT = "logos.ai/engine-sha256"
WORKER_RUNTIME = "/run/logos-worker"
WORKER_PRIVATE = WORKER_RUNTIME + "/private"
ACTIVATE = WORKER_PRIVATE + "/activate"
POD_UID_ENV = {"name": "LOGOS_SNAPSHOT_POD_UID", "valueFrom": {"fieldRef": {"fieldPath": "metadata.uid"}}}
DIGEST_IMAGE = re.compile(r"[^\s@]+@sha256:[0-9a-f]{64}")
SNAPSHOT_NAME = re.compile(r"logos-snapshot-[0-9a-f]{32}")

# The worker image's normal entry point runs only after the client has verified this
# particular restore. A failed operation can never register an unverified snapshot.
START_WORKER = """import os, pathlib, sys, time
directory = pathlib.Path(os.environ["TMPDIR"])
directory.mkdir(mode=0o700, exist_ok=True)
fd = os.open(directory, os.O_DIRECTORY | os.O_NOFOLLOW)
if os.fstat(fd).st_uid != os.geteuid(): sys.exit("runtime directory owner differs from worker")
os.fchmod(fd, 0o700)
os.close(fd)
os.umask(0o077)
with open(os.environ["LOGOS_WORKER_NODE_CONFIG"], "x") as config:
    config.write(sys.argv[1])
while not pathlib.Path(sys.argv[2]).is_file():
    time.sleep(0.25)
os.execv(sys.executable, [sys.executable, "-m", "logos_worker_node.main"])
"""


class ServingCluster(Cluster):
    def get(self, kind, name):
        raw = self.command("get", kind, name, "--ignore-not-found", "-o", "json")
        return json.loads(raw) if raw.strip() else {}

    def delete_pod(self):
        # The run label prevents deletion of a pre-existing worker. Verify the name
        # is free after finalizers and graceful termination before trying another GPU pod.
        self.delete("pods", POD)
        if self.get("pods", POD):
            raise SnapshotError("lane pod name is still occupied; inspect it before retrying")

    def retire_terminated(self, namespace, pod):
        meta = pod["metadata"]
        # Apply the UID *and* the exact observed terminal state atomically at the API server.
        self.command(
            "delete",
            "--raw",
            f"/api/v1/namespaces/{namespace}/pods/{POD}",
            "-f",
            "-",
            data={
                "apiVersion": "v1",
                "kind": "DeleteOptions",
                "preconditions": {"uid": meta["uid"], "resourceVersion": meta["resourceVersion"]},
            },
        )
        deadline = time.monotonic() + self.timeout
        while time.monotonic() < deadline:
            current = self.get("pods", POD)
            if not current:
                return
            if current["metadata"]["uid"] != meta["uid"]:
                raise SnapshotError("a different pod now occupies this lane")
            time.sleep(1)
        raise SnapshotError("terminated pod has not released its name")

    def discard_pending(self, namespace, uid):
        pod = self.get("pods", POD)
        if not pod:
            return
        meta = pod["metadata"]
        if meta["uid"] != uid or meta.get("labels", {}).get(RUN_LABEL) != self.run_id:
            raise SnapshotError("pending pod was replaced; refusing to remove it")
        self.retire_terminated(namespace, pod)

    def wait_engine(self, uid, *, restored):
        if restored:
            self.wait("pods", POD, ["nvidia.com/Restored"])
        deadline = time.monotonic() + self.timeout
        while time.monotonic() < deadline:
            pod = self.get("pods", POD)
            if pod.get("metadata", {}).get("uid") != uid or pod["metadata"].get("deletionTimestamp"):
                raise SnapshotError("engine pod disappeared or was replaced")
            status = pod.get("status", {})
            if status.get("phase") in {"Failed", "Succeeded"}:
                raise SnapshotError("engine pod exited before activation")
            if any(c["name"] == "engine" and c.get("ready") for c in status.get("containerStatuses", [])):
                return
            time.sleep(1)
        raise SnapshotError("timed out waiting for the engine container")

    def check_engine(self, model, uid, *, restored=False, container="engine"):
        result = self.post(
            POD,
            "/v1/completions",
            {"model": model, "prompt": "One", "max_tokens": 1, "temperature": 0},
            recovering=restored,
            expected_uid=uid,
            container=container,
        )
        if (
            result.get("model") != model
            or result.get("usage", {}).get("completion_tokens") != 1
            or not result.get("choices")
        ):
            raise SnapshotError("engine did not complete the one-token request with the configured model")

    def check_rust_server(self, uid, *, container):
        metadata = self.engine_request("GET", POD, "/version", expected_uid=uid, container=container)
        if metadata.get("version") != "0.34.0" or metadata.get("rust_frontend_version") != "0.34.0":
            raise SnapshotError("engine /version must identify vLLM 0.34.0 and Rust API server 0.34.0")

    def activated(self, uid):
        output = self.command(
            "exec",
            POD,
            "-c",
            "worker",
            "--",
            "python3",
            "-c",
            "import os,pathlib,sys\nif os.environ['LOGOS_SNAPSHOT_POD_UID'] != sys.argv[1]: sys.exit('pod changed')"
            "\nprint('active' if pathlib.Path(sys.argv[2]).is_file() else 'waiting')",
            uid,
            ACTIVATE,
        ).strip()
        if output not in {"active", "waiting"}:
            raise SnapshotError("cannot establish whether this worker has been activated")
        return output == "active"

    def activate(self, uid):
        pod = self.get("pods", POD)
        if pod.get("metadata", {}).get("uid") != uid or pod["metadata"].get("labels", {}).get(RUN_LABEL) != self.run_id:
            raise SnapshotError("serving pod changed before worker activation")
        self.command(
            "exec",
            POD,
            "-c",
            "worker",
            "--",
            "python3",
            "-c",
            "import os, pathlib, sys\nif os.environ['LOGOS_SNAPSHOT_POD_UID'] != sys.argv[1]: sys.exit('pod changed')"
            "\npathlib.Path(sys.argv[2]).touch()",
            uid,
            ACTIVATE,
        )


def engine_identity(cluster, cfg):
    policy = cluster.get("networkpolicies", POD).get("spec", {})
    if (
        policy.get("podSelector") != {"matchLabels": {"app.kubernetes.io/name": POD}}
        or "Ingress" not in policy.get("policyTypes", [])
        or policy.get("ingress")
    ):
        raise SnapshotError("install the supplied ingress NetworkPolicy for the Snapshot lane")
    node = cluster.get("nodes", cfg.node_name)
    claim = cluster.get("pvc", cfg.cache_claim)
    node_uid = node.get("metadata", {}).get("uid")
    claim_uid = claim.get("metadata", {}).get("uid")
    if not node_uid or not claim_uid or not claim.get("spec", {}).get("volumeName"):
        raise SnapshotError("select an existing dedicated node and bound model cache claim")
    labels = node["metadata"].get("labels", {})
    gpu = {
        k: labels.get("nvidia.com/" + k)
        for k in (
            "gpu.product",
            "gpu.count",
            "gpu.memory",
            "gpu.compute.major",
            "gpu.compute.minor",
            "cuda.driver-version.full",
            "cuda.runtime-version.full",
        )
    }
    if (
        not all(gpu.values())
        or gpu["gpu.count"] != "1"
        or labels.get("nvidia.com/gpu.sharing-strategy", "none") != "none"
    ):
        raise SnapshotError(
            "a dedicated single GPU with GPU Feature Discovery hardware, driver and CUDA labels is required"
        )
    mig_capable = labels.get("nvidia.com/mig.capable")
    if mig_capable not in {"true", "false"} or (
        mig_capable == "true"
        and (
            labels.get("nvidia.com/mig.config") != "all-disabled"
            or labels.get("nvidia.com/mig.config.state") != "success"
        )
    ):
        raise SnapshotError("a GPU with confirmed disabled MIG is required")
    info = node.get("status", {}).get("nodeInfo", {})
    runtime = {k: info.get(k) for k in ("kernelVersion", "containerRuntimeVersion", "architecture")}
    if not all(runtime.values()):
        raise SnapshotError("node kernel, container runtime and architecture are required")
    identity = {
        "gpu": gpu,
        "runtime": runtime,
        "spec": engine_pod(cfg, "")["spec"],
        "namespace": cfg.namespace,
        "node_uid": node_uid,
        "cache_uid": claim_uid,
        "cache_volume": claim["spec"]["volumeName"],
    }
    return hashlib.sha256(json.dumps(identity, sort_keys=True, separators=(",", ":")).encode()).hexdigest()


def engine_pod(cfg, fingerprint, snapshot=None):
    pod = restore_pod(cfg) if snapshot else source_pod(cfg)
    if not snapshot:
        pod["spec"]["containers"][0]["args"] = engine_arguments(cfg)
    pod["metadata"]["name"] = POD
    pod["metadata"]["labels"]["app.kubernetes.io/name"] = "logos-snapshot-lane"
    pod["spec"]["containers"][0]["env"].append(POD_UID_ENV)
    if cfg.api_server == "rust":
        pod["spec"]["containers"][0]["env"].append({"name": RUST_SERVER_ENV, "value": "1"})
    annotations = pod["metadata"].setdefault("annotations", {})
    annotations[FINGERPRINT] = fingerprint
    if snapshot:
        annotations["nvidia.com/restore-from"] = snapshot
    return pod


def serving_pod(cfg, fingerprint, worker_image, worker_secret, state_claim, calibration_id, *, snapshot=None):
    pod = engine_pod(cfg, fingerprint, snapshot)
    config_path = WORKER_PRIVATE + "/config.yml"
    worker_config = calibration_config(cfg)
    settings = worker_config["engines"]["vllm"]["model_overrides"][cfg.model]
    capability = worker_config["logos"]["capabilities_models"][0]
    worker_config.update(
        attached_engine_port=ENGINE_PORT,
        attached_calibration_id=calibration_id,
        static_lanes=[
            {
                "lane_id": "engine",
                "model": cfg.model,
                "num_parallel": 1,
                "vllm_config": {
                    **{
                        k: v
                        for k, v in settings.items()
                        if k not in ("calibration_kv_cache_memory_bytes", "calibration_fixed_max_model_len")
                    },
                    "tensor_parallel_size": capability["tensor_parallel_size"],
                    "kv_cache_memory_bytes": capability["kv_cache_memory_bytes"],
                },
            }
        ],
    )
    pod["spec"]["containers"].append(
        {
            "name": "worker",
            "image": worker_image,
            "securityContext": {
                "runAsNonRoot": True,
                "runAsUser": 65534,
                "runAsGroup": 65534,
                "allowPrivilegeEscalation": False,
                "readOnlyRootFilesystem": True,
                "capabilities": {"drop": ["ALL"]},
            },
            "command": ["python3", "-c", START_WORKER],
            "args": [json.dumps(worker_config), ACTIVATE],
            "env": [
                POD_UID_ENV,
                {"name": "LOGOS_WORKER_NODE_CONFIG", "value": config_path},
                {"name": "TMPDIR", "value": WORKER_PRIVATE},
                {"name": "LOGOS_STATE_DIR", "value": "/app/data"},
                {"name": "HF_HOME", "value": "/cache/huggingface"},
                {"name": "HF_HUB_OFFLINE", "value": "1"},
                {"name": "NVIDIA_VISIBLE_DEVICES", "value": "void"},
                *[
                    {"name": key, "valueFrom": {"secretKeyRef": {"name": worker_secret, "key": key}}}
                    for key in ("LOGOS_URL", "LOGOS_API_KEY")
                ],
            ],
            "volumeMounts": [
                {"name": "worker-state", "mountPath": "/app/data"},
                {"name": "worker-tmp", "mountPath": WORKER_RUNTIME},
                {"name": "model-cache", "mountPath": "/cache", "readOnly": True},
            ],
            "readinessProbe": {"httpGet": {"path": "/health/attached", "port": 8080}, "periodSeconds": 2},
        }
    )
    pod["spec"]["volumes"].append({"name": "worker-tmp", "emptyDir": {"sizeLimit": "64Mi"}})
    pod["spec"]["volumes"].append({"name": "worker-state", "persistentVolumeClaim": {"claimName": state_claim}})
    return pod


def verify_snapshot(cluster, receipt, fingerprint):
    name = receipt.get("snapshot")
    if not isinstance(name, str) or not SNAPSHOT_NAME.fullmatch(name):
        raise SnapshotError("expected a receipt from this capture command")
    item = cluster.get(SNAPSHOTS, name)
    meta = item.get("metadata", {})
    status = item.get("status", {})
    conditions = {c["type"]: c["status"] for c in status.get("conditions", [])}
    source = item.get("spec", {}).get("source", {}).get("podRef", {})
    expected = (receipt.get("uid"), receipt.get("source_uid"), receipt.get("content"), fingerprint)
    observed = (
        meta.get("uid"),
        source.get("uid"),
        status.get("boundSnapshotContentName"),
        meta.get("annotations", {}).get(FINGERPRINT),
    )
    if (
        not all(expected)
        or expected != observed
        or receipt.get("fingerprint") != fingerprint
        or meta.get("deletionTimestamp")
        or conditions.get("Ready") != "True"
        or conditions.get("Failed") == "True"
        or source.get("name") != POD
        or source.get("containers") != ["engine"]
    ):
        raise SnapshotError("snapshot binding, readiness or engine configuration differs from the capture receipt")
    return name


def capture(cluster, cfg, fingerprint):
    name = "logos-snapshot-" + cluster.run_id
    source_uid = cluster.create(engine_pod(cfg, fingerprint))
    try:
        cluster.wait("pods", POD, ["Ready"])
        if cfg.api_server == "rust":
            cluster.check_rust_server(source_uid, container="engine")
        cluster.check_engine(cfg.model, source_uid)
        cluster.post(POD, "/checkpoint/prepare?mode=wait", expected_uid=source_uid)
        snapshot = pod_snapshot(cfg, source_uid)
        snapshot["metadata"].update(name=name, annotations={FINGERPRINT: fingerprint})
        snapshot["spec"]["source"]["podRef"]["name"] = POD
        uid = cluster.create(snapshot)
        try:
            cluster.wait(SNAPSHOTS, name, ["Ready"])
            status = cluster.get(SNAPSHOTS, name).get("status", {})
            receipt = dict(
                snapshot=name,
                uid=uid,
                source_uid=source_uid,
                content=status.get("boundSnapshotContentName"),
                fingerprint=fingerprint,
            )
            if cfg.api_server == "rust":
                receipt["api_server"] = cfg.api_server
            verify_snapshot(cluster, receipt, fingerprint)
        except (SnapshotError, KeyboardInterrupt):
            cluster.delete(SNAPSHOTS, name)
            raise
    finally:
        cluster.delete_pod()
    return receipt


def serve(
    cluster,
    cfg,
    fingerprint,
    receipt,
    worker_image,
    worker_secret,
    state_claim,
    calibration_id,
    *,
    journal=None,
    pending_uid=None,
    start_mode="restore",
):
    if receipt.get("fingerprint") != fingerprint or receipt.get("api_server", "python") != cfg.api_server:
        raise SnapshotError("hardware or engine configuration changed; recalibrate and capture this deployment")
    if not pending_uid and cluster.get("pods", POD):
        raise SnapshotError("lane pod already exists; drain the dedicated worker before replacing it")
    reason = None
    for mode in (("restore", "cold") if start_mode == "restore" else ("cold",)):
        restored = mode == "restore"
        uid = pending_uid
        pending_uid = None
        try:
            snapshot = verify_snapshot(cluster, receipt, fingerprint) if restored else None
            if uid is None:
                manifest = serving_pod(
                    cfg, fingerprint, worker_image, worker_secret, state_claim, calibration_id, snapshot=snapshot
                )
                if journal:
                    manifest["metadata"].setdefault("annotations", {})[SCOPE_ANNOTATION] = journal.scope
                    journal.write("creating", cluster.run_id, mode)
                uid = cluster.create(manifest)
            if journal:
                journal.write("verifying", cluster.run_id, mode, uid)
            cluster.wait_engine(uid, restored=restored)
            if cfg.api_server == "rust":
                cluster.check_rust_server(uid, container="worker")
            cluster.check_engine(cfg.model, uid, restored=restored, container="worker")
            if restored:
                verify_snapshot(cluster, receipt, fingerprint)
        except (SnapshotError, KeyboardInterrupt) as exc:
            if uid:
                if journal:
                    cluster.discard_pending(cfg.namespace, uid)
                else:
                    cluster.delete_pod()
            elif cluster.get("pods", POD):
                # create may have reached the API before the client lost its reply; resolve from the journal.
                raise
            if isinstance(exc, KeyboardInterrupt) or not restored:
                raise
            reason = str(exc)
            continue
        break
    if engine_identity(cluster, cfg) != fingerprint:
        if journal:
            cluster.discard_pending(cfg.namespace, uid)
        else:
            cluster.delete_pod()
        raise SnapshotError("hardware or engine configuration changed during startup")
    if journal:
        journal.write("activating", cluster.run_id, mode, uid)
    cluster.activate(uid)
    if journal:
        journal.write("active", cluster.run_id, mode, uid)
    try:
        cluster.wait("pods", POD, ["Ready"])
    except SnapshotError as exc:
        raise SnapshotError(f"engine passed via {mode}, worker readiness failed; pod retained: {exc}") from exc
    return {"pod": POD, "uid": uid, "mode": mode, "restore_error": reason}


def reconcile(cluster, cfg, fingerprint, receipt, worker_image, worker_secret, state_claim, calibration_id, state_file):
    args = (cluster, cfg, fingerprint, receipt, worker_image, worker_secret, state_claim, calibration_id)
    desired = serving_pod(cfg, fingerprint, worker_image, worker_secret, state_claim, calibration_id)
    scope = hashlib.sha256(json.dumps([desired, receipt], sort_keys=True).encode()).hexdigest()
    with DeploymentJournal.open(state_file, scope) as journal:
        state = journal.state
        pod = cluster.get("pods", POD)
        phase = state.get("phase", "active")  # Previous journals recorded the UID immediately before activation.
        mode = state.get("mode", "restore")
        if pod:
            intended = desired
            if mode == "restore":
                intended = serving_pod(
                    cfg,
                    fingerprint,
                    worker_image,
                    worker_secret,
                    state_claim,
                    calibration_id,
                    snapshot=receipt.get("snapshot"),
                )
            uid = journal.identify(pod, intended)
            meta = pod["metadata"]
            if meta.get("deletionTimestamp"):
                raise SnapshotError("owned lane deletion has not completed")
            status = pod.get("status", {})
            exited = any(
                c.get("name") in {"engine", "worker"} and "terminated" in c.get("state", {})
                for c in status.get("containerStatuses", [])
            )
            if phase in {"creating", "verifying", "activating"}:
                cluster.run_id = state["run"]
                # Before the touch the worker only waits. After the touch it may be serving live requests:
                # never replay a canary, replace the pod or wake a model on the strength of an ambiguous timeout.
                active = phase == "activating" and (exited or cluster.activated(uid))
                if not active:
                    return serve(*args, journal=journal, pending_uid=uid, start_mode=mode)
                journal.write("active", cluster.run_id, mode, uid)
            if any(c.get("type") == "Ready" and c.get("status") == "True" for c in status.get("conditions", [])):
                return {"pod": POD, "uid": uid, "status": "ready"}
            if not exited:
                raise SnapshotError("owned lane is not ready; no confirmed process exit, retained for inspection")
            cluster.retire_terminated(cfg.namespace, pod)
        elif phase in {"creating", "verifying"}:
            # Retry a possibly in-flight create using the same operation identity.
            cluster.run_id = state["run"]
            return serve(*args, journal=journal, start_mode=mode)
        return serve(*args, journal=journal)


def arguments(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("operation", choices=("calibration-config", "capture", "serve", "reconcile"))
    for name in ("context", "namespace", "node", "image", "model", "revision", "cache-claim"):
        parser.add_argument("--" + name, required=True)
    parser.add_argument("--api-server", choices=("python", "rust"), default="python")
    parser.add_argument(
        "--engine-arg", action="append", default=[], help="Additional vLLM argument, one token per flag"
    )
    parser.add_argument("--receipt", type=state_name, help="Local capture receipt, created exclusively on capture")
    parser.add_argument("--worker-image")
    parser.add_argument("--worker-secret")
    parser.add_argument("--state-file", type=state_name, help="Local persistent pod ownership record for reconcile")
    parser.add_argument("--state-claim")
    parser.add_argument("--calibration-id", type=int, help="Pre-measured Logos calibration ID for this exact lane")
    parser.add_argument("--timeout", type=int, default=900, help="Deadline per cluster operation in seconds")
    args = parser.parse_args(argv)
    if args.timeout < 1 or not DIGEST_IMAGE.fullmatch(args.image):
        parser.error("select an engine image by sha256 digest and a positive timeout")
    if args.operation != "calibration-config" and not args.receipt:
        parser.error("capture and serving require --receipt")
    if args.operation in {"serve", "reconcile"}:
        if args.operation == "reconcile" and (not args.state_file or args.state_file == args.receipt):
            parser.error("reconcile requires a separate --state-file")
        if not DIGEST_IMAGE.fullmatch(args.worker_image or "") or not args.worker_secret or not args.state_claim:
            parser.error("serve requires --worker-image by digest, --worker-secret and --state-claim")
        if not args.calibration_id or args.calibration_id < 1:
            parser.error("serve requires the matching positive --calibration-id")
        if args.state_claim == args.cache_claim:
            parser.error("provide a dedicated worker state claim, separate from the model cache")
    return args


def main(argv=None):
    args = arguments(argv)
    try:
        cfg = EngineConfig(
            args.namespace,
            args.node,
            args.image,
            args.model,
            args.revision,
            args.cache_claim,
            tuple(args.engine_arg),
            args.api_server,
        )
        if args.operation == "calibration-config":
            print(json.dumps(calibration_config(cfg), indent=2))
            return 0
        cluster = ServingCluster(args.context, args.namespace, args.timeout)
        fingerprint = engine_identity(cluster, cfg)
        if args.operation == "capture":
            with new_receipt(args.receipt) as output:
                result = capture(cluster, cfg, fingerprint)
                json.dump(result, output, indent=2)
                output.write("\n")
        else:
            receipt = read_receipt(args.receipt)
            if not isinstance(receipt, dict):
                raise ValueError("the local receipt must contain a JSON object")
            operation = reconcile if args.operation == "reconcile" else serve
            result = operation(
                cluster,
                cfg,
                fingerprint,
                receipt,
                args.worker_image,
                args.worker_secret,
                args.state_claim,
                args.calibration_id,
                **({"state_file": args.state_file} if args.operation == "reconcile" else {}),
            )
        print(json.dumps(result, indent=2))
    except (SnapshotError, ValueError, OSError) as exc:
        print(str(exc), file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
