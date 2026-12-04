"""Namespaced single-GPU engine resources for Snapshot v0.3.0 and vLLM 0.34."""

import json
import re
from dataclasses import dataclass
from pathlib import Path

SOURCE_POD = "source"
RESTORE_POD = "restored"
SNAPSHOT_NAME = "engine"
ENGINE_PORT = 8000
ENGINE_CONTAINER = "engine"

_DNS_LABEL = re.compile(r"[a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?")
_VERSION_TAG = re.compile(r"(?:v?[0-9]+\.[0-9]+\.[0-9][A-Za-z0-9._-]*|(?:sha-)?[0-9a-f]{7,64})")


@dataclass(frozen=True)
class EngineConfig:
    namespace: str
    node_name: str
    image: str
    model: str
    revision: str
    cache_claim: str
    engine_args: tuple[str, ...] = ()
    api_server: str = "python"

    def __post_init__(self):
        if self.api_server not in ("python", "rust"):
            raise ValueError("choose a python or rust API server")
        if (
            not _DNS_LABEL.fullmatch(self.namespace)
            or self.namespace == "default"
            or self.namespace.startswith("kube-")
        ):
            raise ValueError("use a dedicated Snapshot namespace")
        for value in (self.node_name, self.cache_claim):
            if len(value) > 253 or not all(_DNS_LABEL.fullmatch(label) for label in value.split(".")):
                raise ValueError(f"invalid Kubernetes node or PVC name: {value!r}")
        if not re.fullmatch(r"[a-zA-Z0-9_][\w.-]*/[a-zA-Z0-9_][\w.-]*", self.model):
            raise ValueError("model must be an owner/model repository ID")
        if not re.fullmatch(r"[0-9a-f]{40}", self.revision):
            raise ValueError("model revision must be a full Hugging Face commit SHA")
        image_ref, digest_separator, digest = self.image.partition("@")
        image_name, tag_separator, tag = image_ref.rsplit("/", 1)[-1].partition(":")
        if not image_name or any(char.isspace() for char in self.image):
            raise ValueError("invalid engine image")
        if digest_separator:
            if not re.fullmatch(r"sha256:[0-9a-f]{64}", digest):
                raise ValueError("image digest must be sha256 and 64 hexadecimal digits")
        elif not tag_separator or not _VERSION_TAG.fullmatch(tag):
            raise ValueError("select an engine image by digest or explicit version tag")


def _pod(config: EngineConfig, *, restored: bool) -> dict:
    metadata = {
        "name": RESTORE_POD if restored else SOURCE_POD,
        "namespace": config.namespace,
        "labels": {"app.kubernetes.io/name": "logos-nvidia-startup"},
    }
    # Kubernetes mounts an engine-owned 0700 tmpfs subdirectory at Linux's POSIX shared-memory location.
    ipc = json.loads(Path(__file__).with_name("engine-ipc.json").read_text(encoding="utf-8"))
    container = {
        "name": ENGINE_CONTAINER,
        "image": config.image,
        "imagePullPolicy": "IfNotPresent",
        "command": ["vllm", "serve"],
        "args": [
            config.model,
            *config.engine_args,
            "--revision",
            config.revision,
            "--tokenizer-revision",
            config.revision,
            "--host",
            "0.0.0.0",
            "--port",
            str(ENGINE_PORT),
            "--tensor-parallel-size",
            "1",
            "--enable-sleep-mode",
        ],
        "ports": [{"name": "api", "containerPort": ENGINE_PORT}],
        "resources": {"limits": {"nvidia.com/gpu": "1"}},
        "securityContext": {"seccompProfile": {"type": "Localhost", "localhostProfile": "profiles/block-iouring.json"}},
        "env": [
            {"name": "SNAPSHOT_CONTROL_DIR", "value": "/snapshot-control"},
            {"name": "HF_HOME", "value": "/cache/huggingface"},
            {"name": "HF_HUB_OFFLINE", "value": "1"},
            {"name": "HF_HUB_DISABLE_XET", "value": "1"},
            {"name": "VLLM_WORKER_MULTIPROC_METHOD", "value": "spawn"},
            {"name": "VLLM_NO_USAGE_STATS", "value": "1"},
            # The L1 sleep/wake control endpoints need dev mode. Run in a dedicated
            # namespace with restricted pod access. Engine traffic uses the pod network.
            {"name": "VLLM_SERVER_DEV_MODE", "value": "1"},
            {"name": "VLLM_CACHE_ROOT", "value": "/cache/vllm"},
            {"name": "TORCHINDUCTOR_CACHE_DIR", "value": "/cache/torch_inductor"},
            {"name": "TRITON_CACHE_DIR", "value": "/cache/triton"},
            {"name": "FLASHINFER_WORKSPACE_BASE", "value": "/cache"},
        ],
        "volumeMounts": [
            {"name": "model-cache", "mountPath": "/cache"},
            {"name": "snapshot-control", "mountPath": "/snapshot-control", "subPath": ENGINE_CONTAINER},
            ipc["mount"],
        ],
        "readinessProbe": {"httpGet": {"path": "/v1/models", "port": "api"}, "periodSeconds": 1},
    }
    spec = {
        "restartPolicy": "Never",
        "runtimeClassName": "nvidia",
        "automountServiceAccountToken": False,
        "enableServiceLinks": False,
        "affinity": {
            "nodeAffinity": {
                "requiredDuringSchedulingIgnoredDuringExecution": {
                    "nodeSelectorTerms": [
                        {"matchFields": [{"key": "metadata.name", "operator": "In", "values": [config.node_name]}]}
                    ]
                }
            }
        },
        "tolerations": [{"key": "nvidia.com/gpu", "operator": "Exists", "effect": "NoSchedule"}],
        "initContainers": [{**ipc["initializer"], "image": config.image}],
        "containers": [container],
        "volumes": [
            {"name": "model-cache", "persistentVolumeClaim": {"claimName": config.cache_claim}},
            {"name": "snapshot-control", "emptyDir": {}},
            ipc["volume"],
        ],
    }
    if restored:
        metadata["annotations"] = {"nvidia.com/restore-from": SNAPSHOT_NAME}
        # With NRI the restore proxy replaces PID 1. Without it this placeholder
        # keeps the pod alive without starting a second engine on the same GPU.
        container["command"] = ["sleep", "infinity"]
        del container["args"]
        spec["readinessGates"] = [{"conditionType": "nvidia.com/Restored"}]
    return {"apiVersion": "v1", "kind": "Pod", "metadata": metadata, "spec": spec}


def source_pod(config: EngineConfig) -> dict:
    """Run the pinned vLLM engine, also used to measure a normal cold start."""
    return _pod(config, restored=False)


def pod_snapshot(config: EngineConfig, source_uid: str) -> dict:
    """Bind the capture to this source incarnation; the runner initiates the drain."""
    if not source_uid:
        raise ValueError("snapshot requires the UID of the source pod")
    return {
        "apiVersion": "nvidia.com/v1alpha1",
        "kind": "PodSnapshot",
        "metadata": {"name": SNAPSHOT_NAME, "namespace": config.namespace},
        "spec": {
            "source": {"podRef": {"name": SOURCE_POD, "uid": source_uid, "containers": [ENGINE_CONTAINER]}},
            "containers": [
                {
                    "name": ENGINE_CONTAINER,
                    "checkpointReadinessProbe": {"httpGet": {"path": "/checkpoint/status", "port": ENGINE_PORT}},
                    "lifecycle": {"postRestore": {"httpPost": {"path": "/checkpoint/restore", "port": ENGINE_PORT}}},
                }
            ],
        },
    }


def restore_pod(config: EngineConfig) -> dict:
    """Create a fresh destination in the capture namespace on the same node."""
    return _pod(config, restored=True)
