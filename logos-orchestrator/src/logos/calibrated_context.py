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


def minimum_context_tokens(fraction, reported_context, raw_pairs) -> int:
    try:
        share = float(fraction or 0)
    except (TypeError, ValueError):
        return 0
    if not math.isfinite(share) or share <= 0:
        return 0
    try:
        native = int(reported_context or 0)
    except (TypeError, ValueError, OverflowError):
        native = 0
    native = max(0, native, max((length for _, length in parse_kv_context_pairs(raw_pairs)), default=0))
    return int(native * min(1.0, share))
