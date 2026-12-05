"""Kubernetes and in-container HTTP operations shared by Snapshot serving and measurements."""

import json
import subprocess
import time
import uuid

from logos_snapshot_resources import ENGINE_PORT

RUN_LABEL = "logos.ai/snapshot-run"
SNAPSHOTS = "podsnapshots.nvidia.com"


# Run through kubectl exec in the engine container so the checkpoint/dev endpoints
# stay private and the request has the content type required by vLLM.
_ENGINE_REQUEST = """import os
import sys
import urllib.error
import urllib.request
import time
if sys.argv[4] and os.environ.get("LOGOS_SNAPSHOT_POD_UID") != sys.argv[4]:
    sys.exit("pod changed before engine request")
body = sys.stdin.buffer.read() if sys.argv[5] == "POST" else None
request = urllib.request.Request(
    sys.argv[1], data=body, headers={"Content-Type": "application/json"}, method=sys.argv[5]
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


class SnapshotError(RuntimeError):
    """A Kubernetes resource or engine operation could not be verified."""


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
            raise SnapshotError(f"kubectl {args[0]} failed: {exc}") from exc
        if proc.returncode:
            raise SnapshotError(f"kubectl {args[0]} failed: {proc.stderr.strip()[:600]}")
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
                raise SnapshotError(f"{kind}/{name} belongs to another run")
            status = item.get("status", {})
            observed = {c["type"]: c for c in status.get("conditions", [])}
            if status.get("phase") in {"Failed", "Succeeded"} or observed.get("Failed", {}).get("status") == "True":
                raise SnapshotError(
                    f"{kind}/{name} terminated before readiness: {observed.get('Failed', status.get('phase'))}"
                )
            restore = observed.get("nvidia.com/Restored", {})
            if restore.get("status") == "False" and restore.get("reason") in {
                "RestoreFailed",
                "RestoreIncompatible",
                "RestorePartiallySucceeded",
            }:
                raise SnapshotError(f"restore terminated: {restore['reason']}")
            if all(observed.get(key, {}).get("status") == "True" for key in conditions):
                return
            time.sleep(1)
        raise SnapshotError(f"timed out waiting for {kind}/{name} conditions {conditions}")

    def post(self, name, path, payload=None, *, recovering=False, expected_uid="", container="engine"):
        return self.engine_request(
            "POST",
            name,
            path,
            {} if payload is None else payload,
            recovering=recovering,
            expected_uid=expected_uid,
            container=container,
        )

    def engine_request(
        self, method, name, path, payload=None, *, recovering=False, expected_uid="", container="engine"
    ):
        url = f"http://127.0.0.1:{ENGINE_PORT}{path}"
        response = self.command(
            "exec",
            "-i",
            name,
            "-c",
            container,
            "--",
            "python3",
            "-c",
            _ENGINE_REQUEST,
            url,
            str(self.timeout),
            "recovering" if recovering else "ready",
            expected_uid,
            method,
            data=payload,
        )
        try:
            result = json.loads(response) if response.strip() else {}
        except ValueError as exc:
            raise SnapshotError(f"engine {path} returned invalid JSON") from exc
        if not isinstance(result, dict):
            raise SnapshotError(f"engine {path} returned an invalid object")
        return result
