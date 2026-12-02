"""Eligibility for the optional NVIDIA vLLM peer weight loader."""

import hashlib
import ipaddress
import json
import logging
import os
import re
import socket
import subprocess
from collections.abc import Sequence
from pathlib import Path
from urllib.parse import urlsplit

from logos_worker_node.model_express_transport import fabric_environment, transport_unsupported
from logos_worker_node.sharded_checkpoint import resolve_vllm_python

logger = logging.getLogger(__name__)


def validate_server_address(address: str) -> str:
    """Validate a central ModelExpress gRPC host and port, or the disabled default."""
    if not address:
        return ""
    parsed = urlsplit("//" + address)
    if not (re.fullmatch(r"(?:[a-zA-Z0-9.-]+|\[[a-fA-F0-9:.]+\]):[0-9]+", address) and parsed.hostname and parsed.port):
        raise ValueError("model_express_server must be host:port or [IPv6]:port")
    return address


def matches_pinned_revision(extra_args: Sequence[str], revision: str) -> bool:
    """Require the engine and ModelExpress to identify the same immutable checkpoint."""
    if not re.fullmatch(r"[a-f0-9]{40}", revision):
        return False
    pinned_model = False
    tokens = iter(extra_args)
    for token in tokens:
        option, equals, value = token.partition("=")
        option = option.replace("_", "-")
        if option not in ("--revision", "--code-revision", "--tokenizer-revision"):
            return False
        if not equals:
            value = next(tokens, "")
        if value != revision:
            return False
        if option == "--revision":
            pinned_model = True
    return pinned_model


def _check_runtime(python: str, sleep_enabled: bool, cuda_visible_devices: str | None, fabric: dict[str, str]) -> str:
    """Check current GPU registration and native transport diagnostics before every peer attempt."""
    env = {**os.environ, **fabric}
    env["CUDA_DEVICE_ORDER"] = "PCI_BUS_ID"
    if cuda_visible_devices is None:
        env.pop("CUDA_VISIBLE_DEVICES", None)
    else:
        env["CUDA_VISIBLE_DEVICES"] = cuda_visible_devices
    argv = [python, str(Path(__file__).with_name("_model_express_probe.py"))]
    if sleep_enabled:
        argv.append("--sleep")
    result = subprocess.run(
        argv, env=env, stdin=subprocess.DEVNULL, capture_output=True, timeout=30, check=True, text=True
    )
    if transport_unsupported(result.stderr) or transport_unsupported(result.stdout):
        raise ValueError("NIXL or UCX rejected the selected GPU or RDMA transport")
    fingerprint = re.search(r"^LOGOS_MODELEXPRESS_DOMAIN=([0-9a-f]{64})$", result.stdout, re.MULTILINE)
    if not fingerprint:
        raise ValueError("missing ModelExpress runtime fingerprint")
    return fingerprint[1]


def _peer_host(host: str) -> bool:
    # v0.8.0 composes its peer gRPC address as host:port. Use IPv4 or DNS.
    if not re.fullmatch(r"[a-zA-Z0-9.-]+", host) or host.lower().rstrip(".").split(".")[-1] == "localhost":
        return False
    try:
        ip = ipaddress.IPv4Address(host)
    except ipaddress.AddressValueError:
        return bool(
            re.search(r"[a-zA-Z]", host)
            and all(
                re.fullmatch(r"[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?", label)
                for label in host.rstrip(".").split(".")
            )
        )
    return not (ip.is_loopback or ip.is_unspecified or ip.is_multicast or ip.is_link_local)


def _peer_ports(lane_port: int, lane_start: int, lane_end: int, peer_start: int) -> tuple[int, int]:
    peer_end = peer_start + 2 * (lane_end - lane_start + 1) - 1
    if not (1024 <= peer_start <= peer_end <= 65535 and lane_start <= lane_port <= lane_end):
        raise ValueError("invalid ModelExpress port range")
    if peer_start <= lane_end and lane_start <= peer_end:
        raise ValueError("ModelExpress ports overlap the lane ports")
    first = peer_start + 2 * (lane_port - lane_start)
    with socket.socket() as metadata, socket.socket() as grpc:
        metadata.bind(("", first))
        grpc.bind(("", first + 1))
    return first, first + 1


def eligible_environment(
    vllm_binary: str,
    server: str,
    *,
    sleep_enabled: bool,
    revision: str,
    lane_port: int,
    lane_port_start: int,
    lane_port_end: int,
    peer_port_start: int,
    cuda_visible_devices: str | None = None,
) -> dict[str, str] | None:
    """Return lane-local settings when its serving interpreter supports the requested lifecycle."""
    if not server or not re.fullmatch(r"[a-f0-9]{40}", revision):
        return None
    digest = os.environ.get("LOGOS_MODEL_EXPRESS_IMAGE_DIGEST", "")
    host = os.environ.get("MX_WORKER_HOST", "")
    if not re.fullmatch(r"sha256:[0-9a-f]{64}", digest) or not _peer_host(host):
        logger.info(
            "Using the local vLLM loader because the ModelExpress image digest or advertised host is missing or invalid"
        )
        return None
    try:
        validate_server_address(server)
        metadata_port, grpc_port = _peer_ports(lane_port, lane_port_start, lane_port_end, peer_port_start)
        fabric = fabric_environment(os.environ.get("UCX_NET_DEVICES", ""))
        fingerprint = _check_runtime(resolve_vllm_python(vllm_binary), sleep_enabled, cuda_visible_devices, fabric)
    except (OSError, ValueError, subprocess.SubprocessError) as exc:
        logger.info(
            "Using the local vLLM loader because the ModelExpress capability check failed (%s)", type(exc).__name__
        )
        return None
    domain = hashlib.sha256(f"{digest}:{fingerprint}".encode()).hexdigest()
    return {
        **fabric,
        "MX_WORKER_HOST": host,
        "MX_METADATA_PORT": str(metadata_port),
        "MX_WORKER_GRPC_PORT": str(grpc_port),
        "MX_P2P_TOPOLOGY_DOMAIN": "logos-runtime",
        "MX_P2P_TOPOLOGY_ENFORCEMENT": "required",
        "MX_P2P_TOPOLOGY": json.dumps({"logos-runtime": domain}),
        "MX_SERVER_ADDRESS": server,
        "MODEL_EXPRESS_URL": server,
        "MX_METADATA_BACKEND": "server",
        "MX_P2P_METADATA": "1",
        "MX_MODEL_REVISION": revision,
        "MX_MODEL_NAME_OVERRIDE": "",
        "MX_ARTIFACT_TRANSFER": "0",
        "MODEL_EXPRESS_NO_SHARED_STORAGE": "0",
        "MX_MODEL_URI": "",
        "MX_LOAD_PLUGIN": "",
        "MX_LOAD_STRATEGY_CHAIN": "INFERENCE",
        "MODEL_EXPRESS_LOG_LEVEL": "INFO",
    }
