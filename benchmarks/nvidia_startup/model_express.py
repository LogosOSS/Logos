"""ModelExpress weight-transfer arm for the single-GPU Kubernetes startup pilot."""

import argparse
import hashlib
import json
import re
import sys
from copy import deepcopy
from pathlib import Path
from urllib.parse import urlsplit

from snapshot_resources import ENGINE_CONTAINER, PilotConfig, source_pod

# The standalone pilot shares transport settings and log evidence with the worker.
sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "logos-workernode"))
from logos_worker_node.model_express_evidence import PeerLoadEvidence  # noqa: E402
from logos_worker_node.model_express_transport import UCX_ENVIRONMENT  # noqa: E402

MODEL_EXPRESS_VERSION = "0.8.0"
_EXTENDED_RESOURCE = re.compile(r"[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?/[A-Za-z0-9](?:[A-Za-z0-9_.-]*[A-Za-z0-9])?")

# Run inside the receiver after timing, using the same interpreter as the vLLM CLI.
MODEL_EXPRESS_IMAGE_CHECK = (
    "python3",
    "-c",
    f"""from importlib.metadata import version
import sys
if version('modelexpress') != '{MODEL_EXPRESS_VERSION}':
    sys.exit('Expected ModelExpress {MODEL_EXPRESS_VERSION} in the pilot image')
from modelexpress.nixl_transfer import is_nixl_available
from vllm.model_executor.model_loader import _LOAD_FORMAT_TO_MODEL_LOADER
if not is_nixl_available() or 'modelexpress' not in _LOAD_FORMAT_TO_MODEL_LOADER:
    sys.exit('ModelExpress requires NIXL and vLLM native modelexpress loader support')
print('modelexpress=' + version('modelexpress') + ' vllm=' + version('vllm'))
""",
)


def configure_model_express(pod: dict, *, image: str, server_address: str, rdma_resource: str | None = None) -> dict:
    """Configure a plain TP=1 vLLM pod as a peer receiver and potential source."""
    if not re.fullmatch(r"[^\s@]+@sha256:[0-9a-f]{64}", image):
        raise ValueError("The ModelExpress client image must include its SHA-256 digest")
    address = urlsplit("//" + server_address)
    if not (
        address.hostname
        and address.port
        and re.fullmatch(r"(?:[a-zA-Z0-9_.-]+|\[[a-fA-F0-9:.]+\]):[0-9]+", server_address)
    ):
        raise ValueError("Expected the ModelExpress metadata server as host:port")
    if rdma_resource is not None and (
        not _EXTENDED_RESOURCE.fullmatch(rdma_resource) or rdma_resource == "nvidia.com/gpu"
    ):
        raise ValueError("Expected the site's RDMA extended resource, for example rdma/ib")

    manifest = deepcopy(pod)
    engine = next(container for container in manifest["spec"]["containers"] if container["name"] == ENGINE_CONTAINER)
    if any(arg.partition("=")[0].replace("_", "-") == "--load-format" for arg in engine["args"]):
        raise ValueError("The ModelExpress pilot supplies --load-format itself")
    engine["image"] = image
    # The source builder appends its immutable model pin after any optional engine arguments.
    revision_index = len(engine["args"]) - 1 - engine["args"][::-1].index("--revision")
    domain = hashlib.sha256(json.dumps([image.rsplit("@", 1)[1], engine["args"]]).encode()).hexdigest()
    engine["args"].extend(["--load-format", "modelexpress"])
    settings = {
        **UCX_ENVIRONMENT,
        "MX_MODEL_REVISION": engine["args"][revision_index + 1],
        "MX_MODEL_NAME_OVERRIDE": "",
        "MX_P2P_TOPOLOGY": json.dumps({"logos-pilot": domain}),
        "MX_P2P_TOPOLOGY_DOMAIN": "logos-pilot",
        "MX_P2P_TOPOLOGY_ENFORCEMENT": "required",
        "MX_SERVER_ADDRESS": server_address,
        "MODEL_EXPRESS_URL": server_address,
        "MX_METADATA_BACKEND": "server",
        "MX_P2P_METADATA": "1",
        "MX_ARTIFACT_TRANSFER": "0",
        "MODEL_EXPRESS_LOG_LEVEL": "INFO",
    }
    pod_fields = {
        "MX_WORKER_HOST": "status.podIP",
        "POD_IP": "status.podIP",
        "POD_NAME": "metadata.name",
        "POD_NAMESPACE": "metadata.namespace",
        "POD_UID": "metadata.uid",
        "NODE_NAME": "spec.nodeName",
    }
    env = [row for row in engine.get("env", []) if row["name"] not in settings and row["name"] not in pod_fields]
    env.extend({"name": name, "value": value} for name, value in settings.items())
    env.extend({"name": name, "valueFrom": {"fieldRef": {"fieldPath": field}}} for name, field in pod_fields.items())
    engine["env"] = env
    capabilities = engine.setdefault("securityContext", {}).setdefault("capabilities", {}).setdefault("add", [])
    if "IPC_LOCK" not in capabilities:
        capabilities.append("IPC_LOCK")
    if rdma_resource is not None:
        resources = engine.setdefault("resources", {})
        for field in ("limits", "requests"):
            resources.setdefault(field, {})[rdma_resource] = "1"
    return manifest


def model_express_peer_loaded(logs: str) -> bool:
    """Require a completed main-model RDMA load on rank zero, including any fallback decision."""
    evidence = PeerLoadEvidence()
    for line in logs.splitlines():
        evidence.observe(line)
    return evidence.verified


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description="Print the compatible long-lived source Pod as Kubernetes JSON.")
    for option in ("namespace", "node", "image", "model", "revision", "cache-claim", "server"):
        parser.add_argument("--" + option, required=True)
    parser.add_argument("--rdma-resource")
    parser.add_argument("--engine-arg", action="append", default=[])
    options = parser.parse_args()
    try:
        seed_config = PilotConfig(
            options.namespace,
            options.node,
            options.image,
            options.model,
            options.revision,
            options.cache_claim,
            tuple(options.engine_arg),
        )
        seed = configure_model_express(
            source_pod(seed_config),
            image=options.image,
            server_address=options.server,
            rdma_resource=options.rdma_resource,
        )
    except ValueError as exc:
        parser.error(str(exc))
    seed["metadata"]["name"] = "modelexpress-seed"
    print(json.dumps(seed, indent=2))
