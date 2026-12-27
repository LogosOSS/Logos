import csv
import io
import json
import tempfile
import unittest
from contextlib import redirect_stderr
from pathlib import Path

from benchmarks.residency_simulation.compare_replay import compare
from benchmarks.residency_simulation.current_replay import (
    PATTERNS,
    _errors,
    _parse_args,
    _placement_seed,
    _validate_results,
    write_report,
)


def _job(index, **changes):
    return {
        "index": index,
        "model": "sample",
        "prompt_tokens": 10,
        "output_tokens": 12,
        "context_limit": False,
        "arrival_s": index,
        "ok": True,
        "rerouted": False,
        "depth": 0,
        "queue_s": 1,
        "predicted_queue_s": 0,
        "ttft_s": 2,
        "ttlt_s": 5,
        "estimate_s": 0,
        "tier": "warm",
        **changes,
    }


class CurrentReplayTest(unittest.TestCase):
    def test_new_seeds_rotate_known_placements_only_for_resampled_workloads(self):
        base = ["--package", "example", "--out", "reports", "--prepare"]
        self.assertEqual(list(_parse_args(base).seed), [42, 43, 44])
        seeds = [str(n) for n in range(45, 51)]
        flags = [arg for seed in seeds for arg in ("--seed", seed)]
        for start in ("simple", "demand"):
            args = _parse_args([*base, "--workload", "observed", "--start", start, *flags])
            self.assertEqual([_placement_seed(s) for s in args.seed], [42, 43, 44, 42, 43, 44])
        for extra in (
            ["--workload", "control"],
            ["--workload", "observed", "--historical", "historical.json"],
            ["--workload", "observed", "--start", "observed"],
            ["--workload", "observed", "--seed", "45"],
        ):
            with self.subTest(extra=extra), redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                _parse_args([*base, *extra, *flags])

    def test_signed_and_absolute_errors_keep_real_zeros_and_observed_interruptions(self):
        rows = [
            _job(0, shadow_s=2),
            _job(1, ok=False, estimate_s=6, ttlt_s=3600),
            _job(2, estimate_s=None, tier="", shadow_s=0, queue_s=2),
            _job(3, ok=False, ttft_s=None, ttlt_s=3600, estimate_s=None, tier=""),
        ]
        summary = _errors(rows)
        self.assertEqual(summary["timeouts"], 2)
        self.assertEqual(summary["paired"], 2)
        self.assertEqual(summary["estimated_pct"], 50)
        self.assertAlmostEqual(summary["coverage_pct"], 200 / 3)
        self.assertEqual(summary["bias_s"], 1)
        self.assertEqual(summary["signed_p50_s"], 1)
        self.assertEqual(summary["mae_s"], 3)
        self.assertEqual(summary["medae_s"], 3)
        self.assertAlmostEqual(summary["abs_p95_s"], 3.9)
        self.assertEqual(summary["shadow_mae_s"], 1)
        self.assertEqual(summary["queue_paired"], 2)
        self.assertEqual(summary["queue_bias_s"], -1)

    def test_absent_predictions_leave_errors_blank(self):
        summary = _errors([_job(0, ok=False, estimate_s=None, ttft_s=None, ttlt_s=3600)])
        self.assertIsNone(summary["coverage_pct"])
        self.assertIsNone(summary["mae_s"])
        self.assertIsNone(summary["shadow_bias_s"])
        self.assertIsNone(summary["queue_abs_p95_s"])
        self.assertEqual(summary["timeouts"], 1)

    def test_changed_jobs_and_nonfinite_observations_cannot_enter_the_report(self):
        expected = [[_job(0), _job(1)] for _ in PATTERNS]
        for change in ({"index": 1}, {"model": "other"}, {"arrival_s": 1}, {"shadow_s": float("inf")}):
            with self.subTest(change=change), self.assertRaises(ValueError):
                _validate_results(expected, [[{**_job(0), **change}, _job(1)], *expected[1:]])
        with self.assertRaisesRegex(ValueError, "Missing"):
            _validate_results(expected, [[_job(0)], *expected[1:]])

    def test_report_pools_profile_windows_and_distinguishes_slow_tokens_from_missing_tokens(self):
        jobs = [
            _job(0, ttft_s=10, ttlt_s=12),
            _job(1, ttft_s=12, ttlt_s=20, estimate_s=14, tier="cold"),
            _job(2, ok=False, ttft_s=None, ttlt_s=3600, estimate_s=None, tier=""),
        ]
        data = {"seed": 42, "policy": "simple", "patterns": [jobs for _ in PATTERNS]}
        with tempfile.TemporaryDirectory() as d:
            folder = Path(d)
            (folder / "42-simple.in.json").write_text(json.dumps(data))
            (folder / "42-simple.out.json").write_text(json.dumps([jobs[::-1] for _ in PATTERNS]))
            write_report(folder, "control", "simple", [data])
            report = json.loads((folder / "current.json").read_text())
            pooled = report["metrics"][0]
            self.assertEqual(pooled["pattern"], "pooled")
            self.assertEqual(pooled["elapsed_s"], 4 * 3602)
            self.assertEqual(pooled["ttft_gt_10s"], 4)
            self.assertEqual(pooled["ttft_gt_10s_pct"], 50)
            self.assertAlmostEqual(pooled["within_10s_pct"], 100 / 3)
            self.assertEqual(pooled["timeouts"], 4)
            with (folder / "current-tiers.csv").open(newline="") as source:
                tiers = {
                    (row["tier"], row["ttft_filter"]): row
                    for row in csv.DictReader(source)
                    if row["pattern"] == "pooled"
                }
            self.assertEqual(tiers["cold", "gt10"]["paired"], "4")
            self.assertEqual(tiers["warm", "gt10"]["bias_s"], "")
            self.assertEqual(tiers["unavailable", "all"]["timeouts"], "4")

    def test_comparison_rejects_stale_results_or_unpaired_inputs(self):
        with tempfile.TemporaryDirectory() as d:
            base, candidate = Path(d) / "base", Path(d) / "candidate"

            def fixture(folder, initial):
                folder.mkdir(exist_ok=True)
                arms = []
                for policy in ("demand", "simple"):
                    data = dict(
                        seed=42, policy=policy, models={}, initial=initial, patterns=[[_job(0)] for _ in PATTERNS]
                    )
                    (folder / f"42-{policy}.in.json").write_text(json.dumps(data))
                    shadow = 0 if folder == base else 2
                    (folder / f"42-{policy}.out.json").write_text(
                        json.dumps([[_job(0, shadow_s=shadow)] for _ in PATTERNS])
                    )
                    arms.append(data)
                write_report(folder, "control", "simple", arms)

            fixture(base, [])
            fixture(candidate, [])
            report = compare([base], [candidate])
            self.assertEqual(report["same_demand_routes"]["all"]["shadow_paired"], 4)
            self.assertEqual(report["same_demand_routes"]["all"]["shadow_mae_s"], 0)
            with self.assertRaisesRegex(ValueError, "Shadow formula"):
                compare([candidate], [base])
            fixture(candidate, [["other"]])
            with self.assertRaisesRegex(ValueError, "Input mismatch"):
                compare([base], [candidate])
            (candidate / "42-demand.out.json").write_text("[]")
            with self.assertRaisesRegex(ValueError, "Stale summary"):
                compare([base], [candidate])
