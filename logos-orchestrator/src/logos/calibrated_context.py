"""Shared context limits for calibrated worker allocations."""

import math


def parse_kv_context_pairs(raw):
    pairs = []
    for item in raw or []:
        if not isinstance(item, dict):
            continue
        try:
            kv = float(item.get("kv_mb"))
            context = int(item.get("max_model_len"))
        except (TypeError, ValueError, OverflowError):
            continue
        if math.isfinite(kv) and kv > 0 and context > 0:
            pairs.append((kv, context))
    return sorted(pairs)


def native_context_length(reported_context, raw_pairs) -> int:
    """Largest known context from model metadata or observed calibration."""
    try:
        reported = int(reported_context or 0)
    except (TypeError, ValueError, OverflowError):
        reported = 0
    return max(0, reported, max((length for _, length in parse_kv_context_pairs(raw_pairs)), default=0))


def minimum_context_tokens(fraction, reported_context, raw_pairs) -> int:
    try:
        share = float(fraction or 0)
    except (TypeError, ValueError):
        return 0
    if not math.isfinite(share) or share <= 0:
        return 0
    return int(native_context_length(reported_context, raw_pairs) * min(1.0, share))
