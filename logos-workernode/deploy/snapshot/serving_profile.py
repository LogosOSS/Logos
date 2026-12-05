"""One fixed text-generation profile for the normal calibrator and the attached engine."""

import argparse
import re

from logos_snapshot_resources import ENGINE_PORT

RUST_SERVER_ENV = "VLLM_USE_RUST_FRONTEND"


def calibration_config(cfg):
    """Produce ordinary worker YAML data. Typed fields must also reach the calibration plan."""
    parser = argparse.ArgumentParser(add_help=False, allow_abbrev=False, exit_on_error=False)
    parser.add_argument("--max-model-len", default="auto")
    parser.add_argument("--kv-cache-memory-bytes", default="1G")
    parser.add_argument("--gpu-memory-utilization", type=float, default=0.9)
    parser.add_argument("--dtype", choices=("auto", "float16", "bfloat16"), default="auto")
    parser.add_argument(
        "--attention-config.backend",
        dest="attention_backend",
        choices=("TRITON_ATTN", "FLASH_ATTN", "FLASHINFER"),
        default="TRITON_ATTN",
    )
    parser.add_argument("--enforce-eager", action="store_true")
    parser.add_argument("--seed", type=int)
    flags = [token.partition("=")[0] for token in cfg.engine_args if token.startswith("-")]
    if len(flags) != len(set(flags)):
        raise ValueError("specify each static-lane engine flag only once")
    try:
        args, unknown = parser.parse_known_args(cfg.engine_args)
    except argparse.ArgumentError as exc:
        raise ValueError(str(exc)) from exc
    if unknown:
        raise ValueError(f"unsupported static-lane engine argument {unknown[0]!r}")
    if not re.fullmatch(r"[1-9][0-9]*[MG]", args.kv_cache_memory_bytes):
        raise ValueError("--kv-cache-memory-bytes must be a positive whole number of MiB (M) or GiB (G)")
    if args.max_model_len != "auto" and not re.fullmatch(r"[1-9][0-9]*", args.max_model_len):
        raise ValueError("--max-model-len must be auto or a positive integer")
    if not 0.1 <= args.gpu_memory_utilization <= 1:
        raise ValueError("--gpu-memory-utilization must be between 0.1 and 1")
    extra = ["--revision", cfg.revision, "--tokenizer-revision", cfg.revision]
    if args.seed is not None:
        extra.extend(["--seed", str(args.seed)])
    overrides = {
        "extra_args": extra,
        "max_model_len": 0 if args.max_model_len == "auto" else int(args.max_model_len),
        "max_num_seqs": 1,
        "gpu_memory_utilization": args.gpu_memory_utilization,
        "dtype": args.dtype,
        "attention_backend": args.attention_backend,
        "enable_prefix_caching": True,
        "enable_sleep_mode": True,
        "enforce_eager": args.enforce_eager,
        "enable_auto_tool_choice": False,
        "enable_prompt_tokens_details": False,
        "reasoning_parser": "none",
    }
    overrides["calibration_kv_cache_memory_bytes"] = args.kv_cache_memory_bytes
    overrides["calibration_fixed_max_model_len"] = overrides["max_model_len"]
    if cfg.api_server == "rust":
        extra.append("--language-model-only")
        overrides["env_overrides"] = {RUST_SERVER_ENV: "1"}
    return {
        "worker": {"port": 8080, "max_lanes": 1, "prefetch_missing_models": False, "models_path": "/cache"},
        "logos": {
            "enabled": True,
            "capabilities_models": [
                {"model": cfg.model, "tensor_parallel_size": 1, "kv_cache_memory_bytes": args.kv_cache_memory_bytes}
            ],
        },
        "engines": {"vllm": {"model_overrides": {cfg.model: overrides}}},
    }


def engine_arguments(cfg):
    config = calibration_config(cfg)
    model = config["logos"]["capabilities_models"][0]
    plan = config["engines"]["vllm"]["model_overrides"][cfg.model]
    args = [
        cfg.model,
        "--host",
        "0.0.0.0",
        "--port",
        str(ENGINE_PORT),
        "--tensor-parallel-size",
        str(model["tensor_parallel_size"]),
        "--dtype",
        plan["dtype"],
        "--kv-cache-memory-bytes",
        model["kv_cache_memory_bytes"],
        "--enable-sleep-mode",
        "--enable-prefix-caching",
        "--gpu-memory-utilization",
        str(plan["gpu_memory_utilization"]),
        "--max-model-len",
        str(plan["max_model_len"] or "auto"),
        "--max-num-seqs",
        str(plan["max_num_seqs"]),
    ]
    if plan["enforce_eager"]:
        args.append("--enforce-eager")
    return [*args, "--attention-config.backend", plan["attention_backend"], *plan["extra_args"]]
