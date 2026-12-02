"""UCX settings and diagnostics shared by ModelExpress participants."""

import re
from pathlib import Path

# 'rc' includes the verbs transport used for connection setup. 'cuda_copy'
# handles GPU memory locally. TCP is absent from the data transport list.
UCX_ENVIRONMENT = {
    "MX_NIXL_BACKEND": "UCX",
    "UCX_TLS": "rc,cuda_copy",
    "UCX_IB_GPU_DIRECT_RDMA": "y",
    "NIXL_UCX_TLS": "rc,cuda_copy",
    "MX_RDMA_NIC_PIN": "off",
    "UCX_LOG_LEVEL": "warn",
    "UCX_LOG_FILE": "stderr",
    "NIXL_LOG_LEVEL": "WARN",
}


_UNSUPPORTED = re.compile(
    r"UCX CUDA support was not found|GPU memory is not supported|accelerated IB support was not found"
    r"|couldn't enable GPUDirect RDMA|(?:network device|transport)[^\n]{0,200}(?:is|are) not available",
    re.IGNORECASE,
)


def transport_unsupported(output: str) -> bool:
    return _UNSUPPORTED.search(output) is not None


def fabric_environment(device: str, sysfs: Path = Path("/sys/class/infiniband")) -> dict[str, str]:
    match = re.fullmatch(r"([a-zA-Z0-9_][a-zA-Z0-9_.-]*):([1-9][0-9]*)", device)
    if not match:
        raise ValueError("one explicit UCX RDMA device and port is required")
    port = sysfs / match[1] / "ports" / match[2]
    if (port / "state").read_text().strip() != "4: ACTIVE":
        raise ValueError("configured RDMA port is not active")
    if (port / "link_layer").read_text().strip() not in ("InfiniBand", "Ethernet"):
        raise ValueError("configured RDMA port requires InfiniBand or RoCE")
    return {**UCX_ENVIRONMENT, "UCX_NET_DEVICES": device}
