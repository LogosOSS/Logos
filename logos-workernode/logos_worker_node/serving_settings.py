"""Public settings from a launched vLLM command and its engine telemetry."""

import json

from prometheus_client.parser import text_string_to_metric_families

_CACHE_DTYPES = {
    "auto",
    "float16",
    "bfloat16",
    "float32",
    "fp8",
    "fp8_e4m3",
    "fp8_e5m2",
    "fp8_inc",
    "fp8_ds_mla",
    "fp8_e4m3fn",
    "fp8_e4m3fnuz",
    "nvfp4",
    "turboquant_k8v4",
    "turboquant_4bit_nc",
    "turboquant_k3v4_nc",
    "turboquant_3bit_nc",
}


def _public_speculation(value: str) -> str:
    """Expose the known presets only. Custom draft models can contain private paths."""
    try:
        config = json.loads(value)
    except ValueError:
        return "custom"
    if not isinstance(config, dict) or type(config.get("num_speculative_tokens")) is not int:
        return "custom"
    method = config.get("method")
    if method == "qwen3_5_mtp":
        config["method"] = "mtp"
    presets = (
        {"method": "mtp", "num_speculative_tokens": 3},
        {"method": "ngram", "num_speculative_tokens": 3, "prompt_lookup_min": 2, "prompt_lookup_max": 5},
    )
    for preset in presets:
        if config == preset and all(type(config[key]) is type(item) for key, item in preset.items()):
            return json.dumps(preset, separators=(",", ":"))
    return "custom"


def launch_settings(command: list[str]) -> dict[str, str]:
    """Project two comparable controls from the final argv in CLI precedence order."""
    settings = {"kv_cache_dtype": "auto", "speculative_config": ""}
    opaque = set()
    for index, argument in enumerate(command):
        flag, inline, value = argument.partition("=")
        flag = flag.replace("_", "-")
        if flag in {"--config", "-c", "--kv-transfer-config", "--attention-config", "-ac"}:
            # An opaque external/compound config can supply settings absent from argv.
            return {}
        if flag.startswith(("--speculative-config.", "-sc.")) or flag in {
            "--spec-method",
            "--spec-model",
            "--spec-tokens",
        }:
            opaque.add("speculative_config")
        if flag == "--kv-cache-dtype-skip-layers":
            opaque.add("kv_cache_dtype")
        if flag == "-sc":
            flag = "--speculative-config"
        if flag not in {"--kv-cache-dtype", "--speculative-config"}:
            continue
        if not inline:
            value = command[index + 1] if index + 1 < len(command) else ""
        if flag == "--speculative-config":
            settings["speculative_config"] = _public_speculation(value)
        elif value in _CACHE_DTYPES:
            settings["kv_cache_dtype"] = value
        else:
            settings.pop("kv_cache_dtype", None)
    for field in opaque:
        settings.pop(field, None)
    return settings


def observed_cache_dtype(line: str) -> str | None:
    """Read only a concrete cache precision from vLLM's cache configuration gauge."""
    try:
        for family in text_string_to_metric_families(line):
            for sample in family.samples:
                dtype = sample.labels.get("cache_dtype")
                if sample.value == 1 and dtype != "auto" and dtype in _CACHE_DTYPES:
                    return dtype
    except ValueError:
        pass
    return None
