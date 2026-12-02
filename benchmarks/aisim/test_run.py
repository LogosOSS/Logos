"""Check failure modes that an upstream simulation success cannot detect."""

import unittest
from copy import deepcopy

from run import validate_prediction


class TestPrediction(unittest.TestCase):
    def test_incomplete_or_unusable_predictions_fail_the_gate(self):
        scenario = {"engine": {"backend_version": "0.30.0"}}
        trace = [{"input_length": 16, "output_length": 8}]
        valid = {
            "num_requests": 1,
            "completed_requests": 1,
            "num_ttft_samples": 1,
            "num_tpot_samples": 1,
            "total_input_tokens": 16,
            "total_output_tokens": 8,
            "duration_ms": 1000,
            "output_throughput_tok_s": 8.0,
            "p95_ttft_ms": 200,
            "p95_tpot_ms": 20,
            "prediction_provenance": {"aggregated": {"data_version": "0.30.0", "estimator": "op_level"}},
        }
        validate_prediction(valid, scenario, trace)
        for field, value in (
            ("completed_requests", 0),
            ("num_tpot_samples", 0),
            ("total_input_tokens", 32),
            ("p95_ttft_ms", float("nan")),
            ("output_throughput_tok_s", 9.0),
        ):
            with self.subTest(field=field), self.assertRaises(ValueError):
                validate_prediction({**valid, field: value}, scenario, trace)
        wrong_data = deepcopy(valid)
        wrong_data["prediction_provenance"]["aggregated"]["data_version"] = "0.14.0"
        with self.assertRaises(ValueError):
            validate_prediction(wrong_data, scenario, trace)
