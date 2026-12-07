"""Context floors ignore unusable calibration but retain valid measurements."""

import pytest

from logos.calibrated_context import minimum_context_tokens, native_context_length, parse_kv_context_pairs


def test_calibration_uses_only_positive_numeric_measurements():
    rows = [
        None,
        {"kv_mb": "bad", "max_model_len": 65536},
        {"kv_mb": 4096, "max_model_len": float("inf")},
        {"kv_mb": float("inf"), "max_model_len": 65536},
        {"kv_mb": 0, "max_model_len": 65536},
        {"kv_mb": 4096, "max_model_len": -1},
        {"kv_mb": "8192", "max_model_len": "131072"},
        {"kv_mb": 4096, "max_model_len": 65536},
    ]
    assert parse_kv_context_pairs(rows) == [(4096, 65536), (8192, 131072)]
    assert native_context_length("unknown", rows) == 131072
    assert minimum_context_tokens(0.75, 65536, rows) == 98304


@pytest.mark.parametrize("fraction", ["unknown", float("nan"), float("inf"), -1])
def test_invalid_fraction_does_not_create_a_floor(fraction):
    assert minimum_context_tokens(fraction, 65536, None) == 0
