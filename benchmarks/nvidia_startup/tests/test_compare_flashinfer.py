import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

BENCH = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(BENCH))
import compare_flashinfer as bench  # noqa: E402

FULL = "FlashInfer warmup completed in 1.0s (single_prefill=2/2, batch_prefill=1/1, 2 kernels resident on disk)"
SETUP = """
import os, sys
from pathlib import Path
assert 'HF_TOKEN' not in os.environ and 'PYTHONPATH' not in os.environ
cache = Path(os.environ['FLASHINFER_WORKSPACE_BASE'])
assert sys.argv[1:] == ['--workspace-base', str(cache), '--model', 'test-model']
folder = cache / '.cache' / 'flashinfer'
folder.mkdir(parents=True, exist_ok=True)
receipt = folder / '.logos-warmup-test.json'
"""


class ComparisonTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        self.baseline = self.root / "baseline"
        self.candidate = self.root / "candidate"
        self.write_helper(self.baseline, f"print({FULL!r})")
        self.write_helper(
            self.candidate,
            f"print({bench.HIT!r} if receipt.is_file() else {FULL!r})\nreceipt.touch()",
        )

    @staticmethod
    def write_helper(source, body):
        package = source / "logos_worker_node"
        package.mkdir(parents=True, exist_ok=True)
        (package / "__init__.py").touch()
        (package / "flashinfer_warmup.py").write_text(SETUP + body)

    def test_runs_fresh_processes_in_alternating_order_and_separates_setup(self):
        with mock.patch.dict(os.environ, {"HF_TOKEN": "test-secret", "PYTHONPATH": str(self.candidate)}):
            report = bench.compare(self.baseline, self.candidate, ["test-model"], 3, 5)
        runs = report["warm_cache_runs"]
        self.assertEqual(
            [r["arm"] for r in runs], ["baseline", "candidate", "candidate", "baseline", "baseline", "candidate"]
        )
        self.assertEqual(set(report["empty_cache_seconds"]), {"candidate", "baseline"})
        self.assertGreater(report["upgrade_seconds"], 0)
        self.assertGreater(report["repeat_after_install_seconds"], 0)
        self.assertEqual(report["metric"], "flashinfer_helper_wall_seconds")
        for arm in ("candidate", "baseline"):
            times = sorted(r["seconds"] for r in runs if r["arm"] == arm)
            self.assertGreater(times[0], 0)
            self.assertEqual(report["median_seconds"][arm], times[1])

    def test_distinguishes_empty_caches_from_upgrading_existing_kernels(self):
        def fake(source, cache, models, timeout, arm, expect_hit):
            calls.append((source, cache, expect_hit))
            if source == self.candidate and not expect_hit:
                path = cache / ".cache" / "flashinfer"
                path.mkdir(parents=True)
                (path / ".logos-warmup-test.json").touch()
            return len(calls)

        calls = []
        with mock.patch.object(bench, "run_helper", side_effect=fake):
            report = bench.compare(self.baseline, self.candidate, ["test-model"], 1, 5)
        first, fresh = calls[0][1], calls[4][1]
        self.assertNotEqual(first, fresh)
        self.assertEqual(calls[:2], [(self.baseline, first, False), (self.candidate, first, False)])
        self.assertEqual(calls[4:], [(self.candidate, fresh, False), (self.candidate, fresh, True)])
        self.assertEqual(report["empty_cache_seconds"], {"baseline": 1, "candidate": 5})
        self.assertEqual(report["upgrade_seconds"], 2)
        self.assertEqual(report["repeat_after_install_seconds"], 6)
        self.assertEqual(report["median_seconds_saved"], -1)
        self.assertFalse(first.exists() or fresh.exists())

    def test_candidate_must_write_receipt_and_then_report_actual_hit(self):
        self.write_helper(self.candidate, f"print({FULL!r})")
        with self.assertRaisesRegex(ValueError, "did not produce a warmup receipt"):
            bench.compare(self.baseline, self.candidate, ["test-model"], 1, 5)
        self.write_helper(self.candidate, f"print({FULL!r})\nreceipt.touch()")
        with self.assertRaisesRegex(ValueError, "expected verified cache hit"):
            bench.compare(self.baseline, self.candidate, ["test-model"], 1, 5)

    def test_rejects_skipped_partial_and_failed_helpers_without_including_logs(self):
        for body, message in (
            ("print('No CUDA device, skipping warmup')", "did not report a full warmup"),
            (f"print({FULL.replace('1/1', '0/1')!r})", "warmup incomplete"),
            ("print('synthetic-sensitive-content'); raise SystemExit(4)", "exited with status 4"),
            (f"print({bench.HIT!r})", "did not report a full warmup"),
        ):
            with self.subTest(message=message):
                self.write_helper(self.baseline, body)
                with self.assertRaisesRegex(ValueError, message) as caught:
                    bench.compare(self.baseline, self.candidate, ["test-model"], 1, 5)
                self.assertNotIn("synthetic-sensitive-content", str(caught.exception))

    def test_cli_fails_before_launch_for_invalid_inputs(self):
        for candidate, pairs, error in (
            (self.root / "absent", "3", "must contain the Python worker package"),
            (self.baseline, "3", "separate helper files"),
            (self.candidate, "0", "must be positive"),
        ):
            with self.subTest(error=error):
                result = subprocess.run(
                    [
                        sys.executable,
                        str(BENCH / "compare_flashinfer.py"),
                        "--baseline",
                        str(self.baseline),
                        "--candidate",
                        str(candidate),
                        "--pairs",
                        pairs,
                    ],
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertEqual(result.returncode, 1)
                self.assertIn(error, result.stderr)
                self.assertEqual(result.stdout, "")

    def test_timeout_stops_helper(self):
        self.write_helper(self.baseline, "import time\ntime.sleep(30)")
        with self.assertRaisesRegex(ValueError, "baseline helper exceeded 1 seconds"):
            bench.compare(self.baseline, self.candidate, ["test-model"], 1, 1)


if __name__ == "__main__":
    unittest.main()
