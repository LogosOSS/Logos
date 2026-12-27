import csv
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from paper_metrics import reference, summarize, summarize_profiles  # noqa: E402


def _row(arrival, first, last, ok=True, tokens=10):
    return {"ok": ok, "arrival_s": arrival, "ttft_s": first, "ttlt_s": last, "output_tokens": tokens}


class PaperMetricsTest(unittest.TestCase):
    def test_completed_percentiles_and_deadline_penalty(self):
        result = summarize([_row(0, 10, 12), _row(1, 20, 32), _row(3, 1, 50, False)])
        self.assertEqual(result["submitted"], 3)
        self.assertEqual(result["completed"], 2)
        self.assertAlmostEqual(result["completion_pct"], 200 / 3)
        self.assertAlmostEqual(result["within_10s_pct"], 100 / 3)
        self.assertEqual(result["p50"], 15)
        self.assertEqual(result["p95"], 19.5)
        self.assertEqual(result["p99"], 19.9)
        self.assertAlmostEqual(result["all_p99"], 20 + 0.98 * (3600 - 20))
        self.assertEqual(result["ttlt_p50"], 22)
        self.assertEqual(result["ttlt_p95"], 31)
        self.assertAlmostEqual(result["rps"], 2 / 53)
        self.assertAlmostEqual(result["output_tps"], 20 / 53)

    def test_pool_requests_and_add_nonoverlapping_profile_windows(self):
        result = summarize_profiles([[_row(6, 2, 4), _row(5, 1, 8)], [_row(0, 9, 12)]])
        self.assertEqual(result["p50"], 2)
        self.assertEqual(result["elapsed_s"], 20)
        self.assertEqual(result["rps"], 3 / 20)
        self.assertEqual(result["output_tps"], 30 / 20)

    def test_no_completed_requests(self):
        result = summarize([_row(0, None, 4, False)])
        self.assertIsNone(result["p50"])
        self.assertEqual(result["all_p99"], 3600)
        self.assertEqual(result["within_10s_pct"], 0)
        self.assertEqual(result["output_tps"], 0)
        self.assertIsNone(summarize([])["all_p99"])

    def test_invalid_timing_cannot_corrupt_percentiles(self):
        for row in [_row(0, None, 1), _row(0, 2, 1), _row(0, 1, float("nan")), _row(0, 1, float("inf"), False)]:
            with self.assertRaises(ValueError):
                summarize([row])

    def test_multiple_exports_require_an_unambiguous_root(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for name in ("seed42", "full-seed42-20260101"):
                (root / name / "cells").mkdir(parents=True)
            with self.assertRaisesRegex(ValueError, "Ambiguous"):
                reference(root, 42, "simple", "mixed")

    def test_reference_reads_both_export_layouts_and_discards_response_data(self):
        limit = csv.field_size_limit()
        for folder, policy, scenario in [
            ("seed42", "demand", "anontool-sleep"),
            ("full-seed42-20260101", "simple", "anontool-sleep-simple"),
            ("seed42", "lru", "anontool-sleep-lru"),
        ]:
            with tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                path = root / folder / "cells" / scenario / "mixed" / "results_detailed.csv"
                path.parent.mkdir(parents=True)
                path.write_text(
                    "request_id,model,status_code,error,ttft_ms,ttlt_ms,sent_at,completion_tokens,response_text\n"
                    "2,m,200,,500,1000,2026-01-01T00:00:02.500Z,5," + "x" * 200000 + "\n"
                    "1,m,200,timeout,250,3000,2026-01-01T00:00:00Z,1,ignored\n"
                    "3,m,503,,,4000,2026-01-01T00:00:05Z,,\n",
                    encoding="utf-8",
                )
                rows = reference(root, 42, policy, "mixed")
                self.assertEqual(csv.field_size_limit(), limit)
                self.assertEqual(rows[0], dict(_row(2.5, 0.5, 1, tokens=5), model="m", index=2))
                self.assertEqual(rows[1], dict(_row(0, 0.25, 3, False, 1), model="m", index=1))
                self.assertEqual(rows[2], dict(_row(5, None, 4, False, 0), model="m", index=3))
                self.assertEqual(summarize(rows)["rps"], 1 / 9)
