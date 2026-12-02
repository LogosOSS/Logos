"""Prepare the usage values needed for billing."""

import re
from typing import Any

from logos.billing.quantities import derive_billable_quantities
from logos.image_generation_tool import requested_image_models
from logos.responses import extract_service_tier, extract_token_usage


def _get_provider_usage(response: Any) -> dict[str, Any]:
    """Return the standard or Gemini usage object."""
    if not isinstance(response, dict):
        return {}
    for field_name in ("usage", "usageMetadata"):
        usage = response.get(field_name)
        if isinstance(usage, dict):
            return usage
    return {}


def _get_transcription_duration_usage(response: Any, path: str) -> dict[str, Any]:
    """Convert a transcription duration into provider-style usage."""
    if not isinstance(response, dict):
        return {}
    normalized_path = path or ""
    if "audio/speech" in normalized_path or "/videos" in normalized_path or normalized_path.startswith("videos"):
        return {}
    duration = response.get("duration")
    if isinstance(duration, bool):
        return {}
    try:
        return {"seconds": float(duration)} if isinstance(duration, (int, float, str)) else {}
    except ValueError:
        return {}


def _image_token_usage(usage: dict) -> dict[str, int]:
    """Keep only the provider's numeric image billing dimensions."""
    normalized = {}
    for raw, target in (
        ("input_tokens", "prompt_tokens"),
        ("output_tokens", "completion_tokens"),
        ("total_tokens", "total_tokens"),
    ):
        count = usage.get(raw)
        if type(count) is int and count >= 0:
            normalized[target] = count
    for raw, prefix in (("input_tokens_details", "prompt_"), ("output_tokens_details", "completion_")):
        details = usage.get(raw)
        if not isinstance(details, dict):
            continue
        for key in ("image_tokens", "text_tokens", "cached_tokens"):
            count = details.get(key)
            if type(count) is int and count >= 0:
                normalized[prefix + key] = count
    input_details = usage.get("input_tokens_details")
    cached = input_details.get("cached_tokens_details") if isinstance(input_details, dict) else None
    if isinstance(cached, dict):
        for modality in ("text", "image"):
            count = cached.get(f"cached_{modality}_tokens", cached.get(f"{modality}_tokens"))
            if type(count) is int and count >= 0:
                normalized[f"prompt_cache_read_{modality}_tokens"] = count
    return normalized


def image_tool_billing(request: Any, response: Any) -> tuple[str | None, dict[str, int]] | None:
    """Identify a used image tool independently of the primary model's usage."""
    if not isinstance(response, dict):
        return None
    tool_usage = response.get("tool_usage")
    usage = tool_usage.get("image_gen") if isinstance(tool_usage, dict) else None
    quantities = _image_token_usage(usage) if isinstance(usage, dict) else {}
    output = response.get("output")
    calls = [
        item
        for item in (output if isinstance(output, list) else [])
        if isinstance(item, dict) and item.get("type") == "image_generation_call"
    ]
    if not calls and not any(quantities.values()):
        return None
    completed_images = [item for item in calls if isinstance(item.get("result"), str) and item["result"]]
    if completed_images:
        quantities["billed_output_images"] = len(completed_images)
        total_pixels = 0
        for item in completed_images:
            size = item.get("size", response.get("size"))
            match = re.fullmatch(r"([1-9][0-9]{0,4})x([1-9][0-9]{0,4})", size) if isinstance(size, str) else None
            if match is None:
                break
            total_pixels += int(match[1]) * int(match[2])
        else:
            quantities["billed_output_pixels"] = total_pixels
    models = requested_image_models(request) or requested_image_models(response)
    return (models[0] if len(models) == 1 else None), quantities


def finalize_billing_inputs(
    request_payload: Any,
    response_payload: Any,
    path: str,
) -> tuple[dict[str, Any], str | None]:
    """Return normalized usage and the response's service tier."""
    provider_usage = _get_provider_usage(response_payload)
    if not provider_usage:
        provider_usage = _get_transcription_duration_usage(response_payload, path)
    normalized_usage = extract_token_usage(provider_usage) if provider_usage else {}

    direct_image = (path or "").strip("/").split("/")[-2:] in (
        ["images", "generations"],
        ["images", "edits"],
        ["images", "variations"],
    )
    if direct_image and isinstance(response_payload, dict) and isinstance(response_payload.get("data"), list):
        normalized_usage = _image_token_usage(provider_usage)
        normalized_usage["image_generation_request"] = 1
        model = request_payload.get("model") if isinstance(request_payload, dict) else None
        if (
            isinstance(model, str)
            and model.lower().startswith("gpt-image-1")
            and not isinstance(provider_usage.get("output_tokens_details"), dict)
            and "completion_tokens" in normalized_usage
        ):
            normalized_usage["completion_image_tokens"] = normalized_usage["completion_tokens"]

    derived_quantities = derive_billable_quantities(request_payload, response_payload, path)
    for quantity_name, quantity_value in derived_quantities.items():
        normalized_usage.setdefault(quantity_name, quantity_value)

    return normalized_usage, extract_service_tier(response_payload)
