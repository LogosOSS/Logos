"""Measure a single vLLM engine's startup paths on an explicitly selected Kubernetes test node."""

import argparse
import json
import subprocess
import sys
import time
import uuid
from pathlib import Path

from model_express import MODEL_EXPRESS_IMAGE_CHECK, configure_model_express, model_express_peer_loaded
from snapshot_resources import (
    ENGINE_PORT,
    RESTORE_POD,
    SNAPSHOT_NAME,
    SOURCE_POD,
    PilotConfig,
    pod_snapshot,
    restore_pod,
    source_pod,
)

RUN_LABEL = "logos-pilot-run"
SNAPSHOTS = "podsnapshots.nvidia.com"
PEER_POD = "modelexpress"
LOCK_NAME = "logos-nvidia-startup-pilot"


# Run through kubectl exec in the engine container so the checkpoint/dev endpoints
# stay private and the request has the content type required by vLLM.
_ENGINE_POST = """import sys
import urllib.error
import urllib.request
import time
request = urllib.request.Request(
    sys.argv[1], data=sys.stdin.buffer.read(), headers={"Content-Type": "application/json"}, method="POST"
)
attempts = 4 if sys.argv[3] == 'recovering' else 1
for attempt in range(attempts):
    try:
        with urllib.request.urlopen(request, timeout=int(sys.argv[2])) as response:
            sys.stdout.buffer.write(response.read())
        break
    except urllib.error.HTTPError as error:
        if error.code != 503 or attempt == attempts - 1:
            raise
        time.sleep(1)
"""


class PilotError(RuntimeError):
    """A benchmark phase could not supply a valid measurement."""


class Cluster:
    def __init__(self, context, namespace, timeout):
        self.base = ["kubectl", "--context", context, "--namespace", namespace]
        self.timeout = timeout
        self.run_id = uuid.uuid4().hex

    def command(self, *args, data=None, timeout=None):
        deadline = self.timeout if timeout is None else timeout
        try:
            proc = subprocess.run(
                [*self.base, *args],
                input=json.dumps(data) if data is not None else None,
                capture_output=True,
                text=True,
                timeout=deadline,
                check=False,
            )
        except (OSError, subprocess.TimeoutExpired) as exc:
            raise PilotError(f"kubectl {args[0]} failed: {exc}") from exc
        if proc.returncode:
            raise PilotError(f"kubectl {args[0]} failed: {proc.stderr.strip()[:600]}")
        return proc.stdout

    def create(self, manifest):
        manifest["metadata"].setdefault("labels", {})[RUN_LABEL] = self.run_id
        response = self.command("create", "-f", "-", "-o", "json", data=manifest)
        return json.loads(response)["metadata"]["uid"]

    def delete(self, kind, name=None):
        selector = ["-l", f"{RUN_LABEL}={self.run_id}"]
        if name:
            selector.extend(["--field-selector", f"metadata.name={name}"])
        self.command("delete", kind, *selector, "--wait=true", "--ignore-not-found", f"--timeout={self.timeout}s")

    def wait(self, kind, name, conditions):
        deadline = time.monotonic() + self.timeout
        while time.monotonic() < deadline:
            response = self.command("get", kind, name, "-o", "json", timeout=max(1, deadline - time.monotonic()))
            item = json.loads(response)
            if item["metadata"].get("labels", {}).get(RUN_LABEL) != self.run_id:
                raise PilotError(f"{kind}/{name} belongs to another run")
            status = item.get("status", {})
            observed = {c["type"]: c for c in status.get("conditions", [])}
            if status.get("phase") in {"Failed", "Succeeded"} or observed.get("Failed", {}).get("status") == "True":
                raise PilotError(
                    f"{kind}/{name} terminated before readiness: {observed.get('Failed', status.get('phase'))}"
                )
            restore = observed.get("nvidia.com/Restored", {})
            if restore.get("status") == "False" and restore.get("reason") in {
                "RestoreFailed",
                "RestoreIncompatible",
                "RestorePartiallySucceeded",
            }:
                raise PilotError(f"restore terminated: {restore['reason']}")
            if all(observed.get(key, {}).get("status") == "True" for key in conditions):
                return
            time.sleep(1)
        raise PilotError(f"timed out waiting for {kind}/{name} conditions {conditions}")

    def post(self, name, path, payload=None, *, recovering=False):
        url = f"http://127.0.0.1:{ENGINE_PORT}{path}"
        response = self.command(
            "exec",
            "-i",
            name,
            "-c",
            "engine",
            "--",
            "python3",
            "-c",
            _ENGINE_POST,
            url,
            str(self.timeout),
            "recovering" if recovering else "ready",
            data=payload if payload is not None else {},
        )
        return json.loads(response) if response.strip() else {}

    def first_token(self, name, model):
        payload = {"model": model, "prompt": "The number after two is", "max_tokens": 1, "temperature": 0}
        result = self.post(name, "/v1/completions", payload, recovering=name == RESTORE_POD)
        if result.get("usage", {}).get("completion_tokens") != 1 or not result.get("choices"):
            raise PilotError(f"{name} did not complete the one-token request")

    def memory(self, name):
        # The pod's cgroup includes charged file cache. A missing counter is an unavailable sample.
        try:
            raw = self.command("exec", name, "-c", "engine", "--", "cat", "/sys/fs/cgroup/memory.current", timeout=10)
            return int(raw.strip())
        except (PilotError, ValueError):
            return None


def elapsed(start):
    return round(time.monotonic() - start, 3)


def start_pod(cluster, manifest, model, measurements, key, *, restored=False):
    name = manifest["metadata"]["name"]
    start = time.monotonic()
    uid = cluster.create(manifest)
    conditions = ["Ready", "nvidia.com/Restored"] if restored else ["Ready"]
    cluster.wait("pods", name, conditions)
    cluster.first_token(name, model)
    responded_at = time.monotonic()
    measurements[key] = round(responded_at - start, 3)
    return uid, responded_at


def measure_peer(cluster, cfg, args, result):
    pod = configure_model_express(
        source_pod(cfg),
        image=args.model_express_image,
        server_address=args.model_express_server,
        rdma_resource=args.rdma_resource,
    )
    pod["metadata"]["name"] = PEER_POD
    _, responded_at = start_pod(cluster, pod, cfg.model, result, "model_express_start_to_response_s")
    result["model_express_runtime"] = cluster.command(
        "exec", PEER_POD, "-c", "engine", "--", *MODEL_EXPRESS_IMAGE_CHECK
    ).strip()
    logs = cluster.command("logs", PEER_POD, "-c", "engine")
    result["model_express_peer_verified"] = model_express_peer_loaded(logs)
    if not result["model_express_peer_verified"]:
        raise PilotError("ModelExpress served the probe, but a successful peer weight transfer was not verified")
    return responded_at


def measure(cluster, cfg, args, result):
    # This lock serializes the fixed upstream object names within one benchmark namespace.
    cluster.create({"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": LOCK_NAME}})
    source_uid, _ = start_pod(cluster, source_pod(cfg), cfg.model, result, "normal_start_to_response_s")
    cluster.post(SOURCE_POD, "/sleep?level=1")
    result["sleep_pod_memory_bytes"] = cluster.memory(SOURCE_POD)
    start = time.monotonic()
    cluster.post(SOURCE_POD, "/wake_up")
    cluster.first_token(SOURCE_POD, cfg.model)
    result["wake_to_response_s"] = elapsed(start)

    start = time.monotonic()
    cluster.post(SOURCE_POD, "/checkpoint/prepare?mode=wait")
    cluster.create(pod_snapshot(cfg, source_uid))
    cluster.wait(SNAPSHOTS, SNAPSHOT_NAME, ["Ready"])
    result["checkpoint_s"] = elapsed(start)
    cluster.delete("pods", SOURCE_POD)

    peer_tested = False
    restore_start = time.monotonic()
    try:
        start_pod(cluster, restore_pod(cfg), cfg.model, result, "restore_to_response_s", restored=True)
    except PilotError as exc:
        # Keep a failed restore visible even when the ordinary start recovers service.
        result["restore_error"] = str(exc)
        result["failed_restore_s"] = elapsed(restore_start)
        cluster.delete("pods", RESTORE_POD)
        if args.model_express_image:
            try:
                responded_at = measure_peer(cluster, cfg, args, result)
                result["fallback"] = "modelexpress"
                result["failed_restore_to_recovered_response_s"] = round(responded_at - restore_start, 3)
            except PilotError as peer_exc:
                result["model_express_error"] = str(peer_exc)
            finally:
                cluster.delete("pods", PEER_POD)
            peer_tested = True
        if "fallback" not in result:
            _, responded_at = start_pod(
                cluster, source_pod(cfg), cfg.model, result, "fallback_normal_start_to_response_s"
            )
            result["fallback"] = "normal"
            result["failed_restore_to_recovered_response_s"] = round(responded_at - restore_start, 3)
            cluster.delete("pods", SOURCE_POD)
    else:
        cluster.delete("pods", RESTORE_POD)

    if args.model_express_image and not peer_tested:
        measure_peer(cluster, cfg, args, result)
    if "restore_error" in result:
        raise PilotError("snapshot restore failed; see restore_error and fallback in the report")


def arguments(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("context", "namespace", "node", "image", "model", "revision", "cache-claim"):
        parser.add_argument(f"--{name}", required=True)
    parser.add_argument(
        "--engine-arg", action="append", default=[], help="Additional vLLM argument; repeat for each token"
    )
    parser.add_argument("--model-express-image", help="Digest-pinned, compatible ModelExpress vLLM client image")
    parser.add_argument("--model-express-server", help="Metadata service for a separate, warm source replica")
    parser.add_argument("--rdma-resource", help="Site device-plugin resource for the ModelExpress receiver")
    parser.add_argument("--timeout", type=int, default=900, help="Deadline per cluster operation in seconds")
    parser.add_argument("--output", type=Path, required=True, help="New JSON report file")
    args = parser.parse_args(argv)
    if bool(args.model_express_image) != bool(args.model_express_server):
        parser.error("--model-express-image and --model-express-server must be supplied together")
    if args.rdma_resource and not args.model_express_image:
        parser.error("--rdma-resource requires the ModelExpress comparison")
    if args.timeout < 1:
        parser.error("--timeout must be positive")
    return args


def main(argv=None):
    args = arguments(argv)
    cfg = PilotConfig(
        namespace=args.namespace,
        node_name=args.node,
        image=args.image,
        model=args.model,
        revision=args.revision,
        cache_claim=args.cache_claim,
        engine_args=tuple(args.engine_arg),
    )
    cluster = Cluster(args.context, args.namespace, args.timeout)
    report = {
        "run_id": cluster.run_id,
        "model": args.model,
        "model_revision": args.revision,
        "image": args.image,
        "engine_args": args.engine_arg,
        "model_express_image": args.model_express_image,
        "measurements": {},
        "cleanup_errors": [],
    }
    # Reserve the output path before touching the cluster; a retry uses a new file.
    with args.output.open("x", encoding="utf-8") as output:
        try:
            measure(cluster, cfg, args, report["measurements"])
            report["status"] = "ok"
        except (PilotError, ValueError, KeyboardInterrupt) as exc:
            report.update(status="failed", error=str(exc) or "interrupted")
        finally:
            # Release the run lock last. The label also covers a create that reached the API before a timeout.
            for kind in ("pods", SNAPSHOTS, "configmaps"):
                try:
                    cluster.delete(kind)
                except PilotError as exc:
                    report["cleanup_errors"].append(str(exc))
            if report["cleanup_errors"]:
                report["status"] = "failed"
            json.dump(report, output, indent=2)
            output.write("\n")
    print(f"Pilot {report['status']}; report: {args.output}", file=sys.stderr)
    return int(report["status"] != "ok" or bool(report["cleanup_errors"]))


if __name__ == "__main__":
    sys.exit(main())
