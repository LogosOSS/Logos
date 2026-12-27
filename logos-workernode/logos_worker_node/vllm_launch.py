"""Arguments shared by individual vLLM probes and native host launches."""

from __future__ import annotations

import json
import os
import re
import subprocess
from pathlib import Path
from typing import Any, Callable

# The operator's pick inside what the calibration measured; calibration ignores all of them and measures every
# tensor-parallel size that works, the full KV cache range and the contexts it reaches.
SELECTION_KEYS = frozenset({"kv_cache_memory_bytes", "max_model_len", "tensor_parallel_size"})
# A KV size a calibration is pinned to; unlike the pick above, it shapes the
# measurement and therefore belongs to the key.
CALIBRATION_KV_KEY = "calibration_kv_cache_memory_bytes"
CALIBRATION_CONTEXT_KEY = "calibration_fixed_max_model_len"


def calibration_plan(plan: dict[str, Any], *, keep_tensor_parallel: bool = False) -> dict[str, Any]:
    """The plan a calibration measures: the full range, whatever the lane is set to.

    Separate measurement pins select one KV size and, optionally, its exact context.
    The tensor-parallel search drops the chosen size once, before it starts; each
    attempt of that search then keeps the size it was given (``keep_tensor_parallel``).
    """
    left_out = SELECTION_KEYS - {"tensor_parallel_size"} if keep_tensor_parallel else SELECTION_KEYS
    measured = {k: v for k, v in plan.items() if k not in left_out and k != CALIBRATION_KV_KEY}
    pinned = plan.get(CALIBRATION_KV_KEY)
    if pinned:
        measured["kv_cache_memory_bytes"] = pinned
    if CALIBRATION_CONTEXT_KEY in plan:
        context = plan[CALIBRATION_CONTEXT_KEY]
        if not isinstance(pinned, str) or not re.fullmatch(r"[1-9][0-9]*[MG]", pinned):
            raise ValueError(f"{CALIBRATION_CONTEXT_KEY} requires {CALIBRATION_KV_KEY} in whole MiB (M) or GiB (G)")
        if type(context) is not int or context < 0:
            raise ValueError(f"{CALIBRATION_CONTEXT_KEY} must be a nonnegative integer (0 for auto)")
        measured["max_model_len"] = context
    return measured


# Files of a Hugging Face repo that vLLM never loads. ``original/`` holds the
# pre-transformers consolidated weights (Llama, gpt-oss) and duplicates the
# safetensors at the repo root, doubling the download and the disk footprint.
HF_REDUNDANT_WEIGHT_PATTERNS = ["original/*"]

MODEL_PATH_PLACEHOLDER = "{model_path}"


_ADAPTER_CONFIG_NAME = "adapter_config.json"
_ADAPTER_WEIGHT_NAMES = ("adapter_model.safetensors", "adapter_model.bin")


def resolve_model_snapshot(
    model: str,
    hf_home: str | None,
    *,
    token: str | None = None,
    revision: str | None = None,
    local_files_only: bool | None = None,
    allow_patterns: list[str] | None = None,
) -> str:
    """Local snapshot directory of a Hugging Face model, downloading it when missing.

    A local directory is returned unchanged. ``token`` is the effective lane
    ``HF_TOKEN`` (worker env plus ``vllm_config.env_overrides``); when omitted,
    the worker process environment is used. ``revision`` is the pin vLLM loads
    via ``--revision``, when present.

    ``local_files_only`` defaults to try the cache first, then download. Pass
    ``False`` to force a network fetch (e.g. when a cached snapshot is only a
    partial tree and referenced adapter files are still missing).
    ``allow_patterns`` narrows a forced download to specific files under the
    snapshot (for example a LoRA adapter directory).
    """
    if Path(model).is_dir():
        return str(Path(model).resolve())
    from huggingface_hub import snapshot_download

    cache_dir = os.path.join(hf_home, "hub") if hf_home else None
    effective_token = token if token is not None else (os.environ.get("HF_TOKEN") or None)
    kwargs: dict[str, Any] = {
        "repo_id": model,
        "cache_dir": cache_dir,
        "token": effective_token,
        "ignore_patterns": HF_REDUNDANT_WEIGHT_PATTERNS,
    }
    if revision:
        kwargs["revision"] = revision
    if allow_patterns:
        kwargs["allow_patterns"] = allow_patterns
    if local_files_only is False:
        return snapshot_download(**kwargs)
    try:
        return snapshot_download(**kwargs, local_files_only=True)
    except Exception:
        return snapshot_download(**kwargs)


def _placeholder_rel_suffix(arg: str, start: int) -> tuple[str, int]:
    """Return the path suffix after ``{model_path}`` at ``start``, and the next search index."""
    pos = arg.find(MODEL_PATH_PLACEHOLDER, start)
    if pos < 0:
        return "", -1
    after = arg[pos + len(MODEL_PATH_PLACEHOLDER) :]
    rel = ""
    for ch in after:
        if ch in " \t,;=":
            break
        rel += ch
    return rel, pos + len(MODEL_PATH_PLACEHOLDER)


def _placeholder_targets(cmd: list[str], snapshot: str) -> list[Path]:
    """Paths under the snapshot that ``{model_path}`` expansions must resolve to.

    For ``jev-decision={model_path}/adapter_vllm`` the target is
    ``<snapshot>/adapter_vllm``. A bare ``{model_path}`` is the snapshot root
    that ``snapshot_download`` already returned, so it is not listed. Trailing
    path characters stop at whitespace or ``,;=``.
    """
    targets: list[Path] = []
    for arg in cmd:
        start = 0
        while True:
            rel, start = _placeholder_rel_suffix(arg, start)
            if start < 0:
                break
            if rel:
                targets.append(Path(f"{snapshot}{rel}") if rel.startswith("/") else Path(snapshot) / rel)
    return targets


def _lora_module_targets(cmd: list[str], snapshot: str) -> set[Path]:
    """``{model_path}`` expansions that are values of ``--lora-modules``."""
    targets: set[Path] = set()
    pending_value = False
    for arg in cmd:
        scan = arg
        if pending_value:
            pending_value = False
        elif arg == "--lora-modules":
            pending_value = True
            continue
        elif arg.startswith("--lora-modules="):
            scan = arg.split("=", 1)[1]
        else:
            continue
        start = 0
        while True:
            rel, start = _placeholder_rel_suffix(scan, start)
            if start < 0:
                break
            if rel:
                targets.add(Path(f"{snapshot}{rel}") if rel.startswith("/") else Path(snapshot) / rel)
    return targets


def _is_lora_adapter_target(path: Path, *, used_as_lora_module: bool) -> bool:
    """True when ``path`` is (or should be) a LoRA adapter directory."""
    if used_as_lora_module:
        return True
    return (path / _ADAPTER_CONFIG_NAME).is_file()


def _adapter_is_complete(path: Path) -> bool:
    """True when ``path`` has ``adapter_config.json`` and supported adapter weights."""
    if not path.is_dir():
        return False
    if not (path / _ADAPTER_CONFIG_NAME).is_file():
        return False
    return any((path / name).is_file() for name in _ADAPTER_WEIGHT_NAMES)


def _placeholder_target_ready(path: Path, *, used_as_lora_module: bool) -> bool:
    """Existence check; LoRA adapter dirs also need config + weights."""
    if _is_lora_adapter_target(path, used_as_lora_module=used_as_lora_module):
        return _adapter_is_complete(path)
    return path.exists()


def _adapter_allow_patterns(cmd: list[str], snapshot: str, incomplete: list[Path]) -> list[str] | None:
    """Narrow a forced download to incomplete LoRA adapter dirs when that is sufficient."""
    if not incomplete:
        return None
    snapshot_path = Path(snapshot)
    lora_targets = _lora_module_targets(cmd, snapshot)
    patterns: list[str] = []
    for path in incomplete:
        if not _is_lora_adapter_target(path, used_as_lora_module=path in lora_targets):
            return None
        try:
            rel = path.relative_to(snapshot_path).as_posix()
        except ValueError:
            return None
        patterns.append(f"{rel}/**")
        patterns.append(rel)
    return patterns or None


def _incomplete_placeholder_targets(cmd: list[str], snapshot: str) -> list[Path]:
    lora_targets = _lora_module_targets(cmd, snapshot)
    return [
        path
        for path in _placeholder_targets(cmd, snapshot)
        if not _placeholder_target_ready(path, used_as_lora_module=path in lora_targets)
    ]


def _adapter_missing_detail(path: Path) -> str:
    missing: list[str] = []
    if not (path / _ADAPTER_CONFIG_NAME).is_file():
        missing.append(_ADAPTER_CONFIG_NAME)
    if not any((path / name).is_file() for name in _ADAPTER_WEIGHT_NAMES):
        missing.append(" or ".join(_ADAPTER_WEIGHT_NAMES))
    return ", ".join(missing) if missing else "required adapter files"


def expand_model_path(
    cmd: list[str],
    model: str,
    hf_home: str | None,
    token: str | None = None,
) -> list[str]:
    """Replace ``{model_path}`` in vLLM arguments with the model's local snapshot directory.

    Lets per-model ``extra_args`` reference files shipped inside the checkpoint,
    e.g. ``--lora-modules jev-decision={model_path}/adapter_vllm``.
    ``token`` is the effective lane ``HF_TOKEN`` after ``_build_env``.

    A cached HF snapshot can be only a partial tree (for example a metadata
    lookup that wrote ``config.json`` alone, or an adapter directory without
    weights). Before the expanded command is accepted, every path that
    ``{model_path}`` points at must exist; LoRA adapter targets must also
    include ``adapter_config.json`` and ``adapter_model.safetensors`` or
    ``adapter_model.bin``. Missing files are downloaded at the requested
    revision.
    """
    if not any(MODEL_PATH_PLACEHOLDER in arg for arg in cmd):
        return cmd
    from logos_worker_node.calibration import extract_revision_arg

    revision = extract_revision_arg(cmd)
    snapshot = resolve_model_snapshot(model, hf_home, token=token, revision=revision)
    if not Path(model).is_dir():
        incomplete = _incomplete_placeholder_targets(cmd, snapshot)
        if incomplete:
            allow_patterns = _adapter_allow_patterns(cmd, snapshot, incomplete)
            snapshot = resolve_model_snapshot(
                model,
                hf_home,
                token=token,
                revision=revision,
                local_files_only=False,
                allow_patterns=allow_patterns,
            )
            still_missing = _incomplete_placeholder_targets(cmd, snapshot)
            if still_missing:
                details = "; ".join(f"{path}: missing {_adapter_missing_detail(path)}" for path in still_missing)
                raise FileNotFoundError(
                    f"Hugging Face snapshot for {model!r} is still missing files required by "
                    f"{{model_path}} expansions after download ({details})"
                )
    return [arg.replace(MODEL_PATH_PLACEHOLDER, snapshot) for arg in cmd]


ATTENTION_BACKEND_FLAG = "--attention-config.backend"

# nvidia-smi compute capabilities of this node, e.g. "7.5" or "7.5;8.6".
# None = not probed yet, "" = probed and no GPU found.
_cached_cuda_arch: str | None = None


def detect_cuda_arch() -> str | None:
    """Return the node's GPU compute capabilities via nvidia-smi, cached per process."""
    global _cached_cuda_arch
    if _cached_cuda_arch is not None:
        return _cached_cuda_arch or None
    try:
        result = subprocess.run(
            ["nvidia-smi", "--query-gpu=compute_cap", "--format=csv,noheader"],
            capture_output=True,
            text=True,
            timeout=10,
        )
        if result.returncode == 0:
            caps = {line.strip() for line in result.stdout.strip().splitlines() if line.strip()}
            if caps:
                _cached_cuda_arch = ";".join(sorted(caps))
                return _cached_cuda_arch
    except Exception:
        pass
    _cached_cuda_arch = ""
    return None


def auto_attention_backend(cuda_arch: str | None) -> str:
    """Attention backend for a node without an explicit override.

    Returns TRITON_ATTN when every GPU is pre-Ampere (compute < 8.0), where
    FlashInfer JIT crashes the driver. Returns "" otherwise (mixed nodes, Ampere+
    or unknown) so vLLM picks its own default.
    """
    if not cuda_arch:
        return ""
    try:
        caps = [float(c) for c in cuda_arch.split(";") if c.strip()]
    except ValueError:
        return ""
    if caps and max(caps) < 8.0:
        return "TRITON_ATTN"
    return ""


def reset_cuda_arch_cache() -> None:
    """Forget the detected compute capabilities, so the next call probes again."""
    global _cached_cuda_arch
    _cached_cuda_arch = None


_BACKEND_FLAGS = ("--attention-backend", f"{ATTENTION_BACKEND_FLAG}", "-ac.backend")
_ATTENTION_CONFIG_FLAGS = ("--attention-config", "-ac")


def _config_value_sets_backend(value: str) -> bool:
    """True when an ``--attention-config`` value (JSON or ``key=value``) names a backend."""
    try:
        parsed = json.loads(value)
    except ValueError:
        return re.search(r"(^|[,\s])backend\s*=", value) is not None
    return isinstance(parsed, dict) and "backend" in parsed


def extra_args_set_attention_backend(extra_args: list[str] | None) -> bool:
    """True when raw vLLM args already choose the attention backend.

    Other attention settings, such as ``--attention-config.flash_attn_version``,
    leave the backend choice open.
    """
    args = [str(arg) for arg in (extra_args or [])]
    for index, arg in enumerate(args):
        name, has_value, inline = arg.partition("=")
        if name in _BACKEND_FLAGS:
            return True
        if name in _ATTENTION_CONFIG_FLAGS:
            value = inline if has_value else (args[index + 1] if index + 1 < len(args) else "")
            if _config_value_sets_backend(value):
                return True
    return False


def resolve_attention_backend(
    explicit_backend: str,
    extra_args: list[str] | None,
    auto_backend: Callable[[], str],
) -> str:
    """The backend Logos passes as ``--attention-config.backend``, or "" for none.

    An explicit ``attention_backend`` wins, otherwise ``auto_backend`` decides.
    Nothing is passed when ``extra_args`` already set the backend, so the
    command carries a single choice and the operator's raw flag is the one used.
    """
    if extra_args_set_attention_backend(extra_args):
        return ""
    return str(explicit_backend or "").strip() or auto_backend()


def attention_backend_args(
    explicit_backend: str,
    extra_args: list[str] | None,
    auto_backend: Callable[[], str],
) -> list[str]:
    """The ``--attention-config.backend`` arguments a lane (or its probe) runs with."""
    backend = resolve_attention_backend(explicit_backend, extra_args, auto_backend)
    return [ATTENTION_BACKEND_FLAG, backend] if backend else []
