import csv
import hashlib
import json
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import paper_calibration as calibration  # noqa: E402


class PaperCalibrationTest(unittest.TestCase):
    def test_midpoint_excludes_finished_streams(self):
        samples = [(0, 4, 1), (0, 2, 2), (3, 5, 3)]
        self.assertEqual(calibration._decode_buckets(samples), [[1, 3], [2], [], []])

    def test_control_only_and_no_request_content_in_profile(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            control = root / "seed42/cells/anontool-nosleep"
            for pattern, n in zip(("burst", "mixed", "poisson", "sequential"), (1, 2, 5, 17), strict=True):
                path = control / pattern / "results_detailed.csv"
                path.parent.mkdir(parents=True)
                self._cell(path, n)
            snapshot = {
                "calibration_max_model_len": 100,
                "tensor_parallel_size": 1,
                "sleeping_residual_mb": 10,
                "kv_budget_mb": 20,
                "wake_from_sleep_time_s": 1,
            }
            workers = {
                "private-a": {"m": dict(snapshot, cold_load_time_s=20)},
                "private-b": {"m": dict(snapshot, cold_load_time_s=30)},
            }
            (control / "burst/model_profiles_calibration.json").write_text(json.dumps(workers))
            prefill = root / "fallback.json"
            prefill.write_text(json.dumps({"models": {"m": {"prefill_tokens_s": 456}}}))
            limit = csv.field_size_limit()
            with (
                patch.object(calibration, "_PREFILL", prefill),
                patch.object(calibration, "_HARDWARE", {"m": (80, 90)}),
            ):
                result = calibration.calibrate(root)
            self.assertEqual(csv.field_size_limit(), limit)
            self.assertNotIn("private", json.dumps(result))
            model = result["models"]["m"]
            self.assertEqual(model["cold_load_time_s"], 25)
            self.assertEqual(model["loaded_vram_mb"], 80)
            self.assertEqual(model["kv_tokens"], 90)
            self.assertEqual(model["prefill_tokens_s"], 456)
            self.assertEqual(model["decode_s"], [0.001, 0.002, 0.005, 0.017])
            self.assertEqual(model["pairs"], [[10, 8]] * 25 + [[15, 85]] * 4)
            provenance = result["provenance"]
            self.assertEqual(provenance["length_limited"], 4)
            self.assertEqual(provenance["decode_samples"]["m"], [1, 2, 5, 17])
            self.assertEqual(len(provenance["sha256"]), 6)
            self.assertEqual(provenance["sha256"]["fallback.json"], hashlib.sha256(prefill.read_bytes()).hexdigest())

    @staticmethod
    def _cell(path, n):
        with path.open("w", newline="") as out:
            writer = csv.writer(out)
            writer.writerow(
                "request_id,model,status_code,finish_reason,prompt_tokens,completion_tokens,error,"
                "sent_at,ttft_ms,received_at,tpot_ms,response_text".split(",")
            )
            for i in range(n):
                writer.writerow(
                    [
                        f"private-{i}",
                        "m",
                        200,
                        "stop",
                        10,
                        8,
                        "",
                        "2026-01-01T00:00:00Z",
                        50,
                        "2026-01-01T00:00:01Z",
                        n,
                        "private" + "x" * (200000 if i == 0 else 0),
                    ]
                )
            writer.writerow(["limited", "m", 200, "length", 15, 85, "context"])
            for i in range(n + 1, 1500):
                writer.writerow([i, "m", 200, "", "", "", "timeout"])

    def test_invalid_timing_and_incomplete_cells_fail_closed(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "cell.csv"
            self._cell(path, 1)
            text = path.read_text().splitlines()
            limit = csv.field_size_limit()
            for data, error in [
                (text[:2], "1,500"),
                (text[:2] + text[1:2], "Duplicate"),
                ([text[0], text[1].replace(",50,", ",nan,")], "timing"),
            ]:
                path.write_text("\n".join(data))
                with self.assertRaisesRegex(ValueError, error):
                    calibration._read_cell(path, {"m": 100}, {"m": []}, {})
                self.assertEqual(csv.field_size_limit(), limit)
