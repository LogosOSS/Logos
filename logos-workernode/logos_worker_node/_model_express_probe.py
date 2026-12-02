"""Check the selected vLLM interpreter and its transport in a short-lived subprocess."""

import hashlib
import json
import sys
from importlib.metadata import version


def main() -> int:
    if version("modelexpress") != "0.8.0" or version("nixl-cu13") != "1.5.2":
        return 1
    import torch  # noqa: PLC0415
    from modelexpress._nixl import load_nixl_api  # noqa: PLC0415
    from modelexpress.engines.vllm.loader import MxModelLoader  # noqa: PLC0415
    from vllm.model_executor.model_loader import _LOAD_FORMAT_TO_MODEL_LOADER  # noqa: PLC0415
    from vllm.model_executor.model_loader.modelexpress_loader import ModelExpressModelLoader  # noqa: PLC0415

    if not torch.version.cuda or not torch.cuda.is_available():
        return 1
    if not callable(getattr(MxModelLoader, "load_model", None)):
        return 1
    if _LOAD_FORMAT_TO_MODEL_LOADER.get("modelexpress") is not ModelExpressModelLoader:
        return 1
    # Native hooks must forward to the active peer loader. BaseModelLoader
    # alone has no-op defaults and cannot withdraw a sleeping source.
    if "--sleep" in sys.argv and not all(
        name in ModelExpressModelLoader.__dict__ for name in ("on_sleep", "on_wake_up", "reload_model")
    ):
        return 1
    nixl = load_nixl_api()
    if nixl is None:
        return 1
    agent = nixl.nixl_agent("logos-capability-probe", nixl.nixl_agent_config(backends=["UCX"]))
    if "VRAM_SEG" not in agent.get_backend_mem_types("UCX"):
        return 1
    # Exercise the same per-tensor registration path used by ModelExpress.
    # This agent keeps its metadata local and starts no peer listener.
    tensor = torch.empty(4096, dtype=torch.uint8, device="cuda:0")
    handle = agent.register_memory([tensor], backends=["UCX"])
    if handle is None:
        return 1
    try:
        if not agent.get_agent_metadata():
            return 1
    finally:
        agent.deregister_memory(handle, backends=["UCX"])
    identity = (
        version("vllm"),
        str(torch.__version__),
        torch.version.git_version,
        torch.version.cuda,
        torch.cuda.get_device_capability(0),
        torch.cuda.get_device_name(0),
    )
    print("LOGOS_MODELEXPRESS_DOMAIN=" + hashlib.sha256(json.dumps(identity).encode()).hexdigest())
    return 0


if __name__ == "__main__":
    sys.exit(main())
