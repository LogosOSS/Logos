import csv
import io
import json
import tempfile
import unittest
from contextlib import redirect_stderr
from pathlib import Path
from unittest.mock import patch

from benchmarks.residency_simulation import current_replay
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
    def test_worker_feedback_requires_a_matching_replay_binary(self):
        flags = ["--package", "example", "--out", "reports", "--prepare"]
        self.assertFalse(_parse_args(flags).worker_feedback)
        self.assertTrue(_parse_args([*flags, "--worker-feedback"]).worker_feedback)
        jobs = [[_job(i)] for i, _ in enumerate(PATTERNS)]
        measured = [[_job(i, worker_feedback=True)] for i, _ in enumerate(PATTERNS)]
        _validate_results(jobs, measured, worker_feedback=True)
        with self.assertRaisesRegex(ValueError, "feedback mode"):
            _validate_results(jobs, jobs, worker_feedback=True)
        with self.assertRaisesRegex(ValueError, "feedback mode"):
            _validate_results(jobs, measured)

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
            ["--workload", "long", "--start", "observed"],
            ["--workload", "observed", "--start", "observed"],
            ["--workload", "observed", "--seed", "45"],
        ):
            with self.subTest(extra=extra), redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                _parse_args([*base, *extra, *flags])

    def test_long_workload_applies_the_same_stress_schedule_to_both_policies(self):
        args = _parse_args(
            ["--package", "example", "--out", "reports", "--prepare", "--workload", "long", "--seed", "45"]
        )
        profile = {"models": {}}
        inputs = {name: [_job(i)] for i, name in enumerate(PATTERNS)}
        with (
            patch.object(current_replay, "calibrate", return_value=profile),
            patch.object(current_replay, "validate_controls"),
            patch.object(current_replay, "_initial", return_value=[]),
            patch.object(current_replay, "schedules", return_value=inputs) as schedules,
        ):
            simple, demand = current_replay._inputs(args.package, args.workload, args.start, seeds=args.seed)
        schedules.assert_called_once_with(profile, 45, True)
        self.assertEqual(simple["patterns"], demand["patterns"])
        self.assertEqual(simple["patterns"], list(inputs.values()))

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
        for change in (
            {"index": 1},
            {"model": "other"},
            {"arrival_s": 1},
            {"shadow_s": float("inf")},
            {"first_s": -1},
            {"served_s": True},
            {"served_first_s": float("nan")},
            {"served_shadow_s": -1},
        ):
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
            self.assertNotIn("served_provider", report["same_demand_routes"])
            with self.assertRaisesRegex(ValueError, "Shadow formula"):
                compare([candidate], [base])
            fixture(candidate, [["other"]])
            with self.assertRaisesRegex(ValueError, "Input mismatch"):
                compare([base], [candidate])
            (candidate / "42-demand.out.json").write_text("[]")
            with self.assertRaisesRegex(ValueError, "Stale summary"):
                compare([base], [candidate])

    def test_three_builds_compare_forecasts_on_candidate_routes_only(self):
        with tempfile.TemporaryDirectory() as d:
            base, first, candidate = [Path(d) / name for name in ("base", "first", "candidate")]

            def fixture(folder, forecast, *, initial=None, **changes):
                folder.mkdir(exist_ok=True)
                arms = []
                for policy in ("demand", "simple"):
                    jobs = [_job(0), _job(1, tier="sleeping_reclaim", ttft_s=12, ttlt_s=14, rerouted=True)]
                    data = dict(seed=42, policy=policy, models={}, initial=initial, patterns=[jobs] * len(PATTERNS))
                    (folder / f"42-{policy}.in.json").write_text(json.dumps(data))
                    output = [{**job, "estimate_s": forecast, "shadow_s": 0} for job in jobs]
                    if folder == candidate:
                        for row in output:
                            row["first_s"] = 4
                        output[1].update(served_s=11, served_first_s=10, served_shadow_s=0)
                    output[1].update(changes)
                    (folder / f"42-{policy}.out.json").write_text(json.dumps([output] * len(PATTERNS)))
                    arms.append(data)
                write_report(folder, "control", "simple", arms)

            fixture(base, 0)
            fixture(first, 3)
            fixture(candidate, 5)
            # An older first-correction summary has only routing and shadow errors.
            path = first / "current.json"
            legacy = json.loads(path.read_text())
            for row in legacy["metrics"]:
                for key in list(row):
                    if key.startswith("first_") and key != "first_tokens":
                        row.pop(key)
            path.write_text(json.dumps(legacy))
            report = compare([base], [candidate], first=[first])
            self.assertEqual(report["scheduling"]["first-demand"]["medians"]["bias_s"], -4)
            routes = report["same_demand_routes"]
            self.assertEqual(routes["all"]["first_paired"], 8)
            self.assertEqual(routes["warm"]["first_bias_s"], 2)
            self.assertEqual(routes["gt10"]["first_bias_s"], -8)
            self.assertEqual(routes["reclaim"]["first_bias_s"], -8)
            self.assertEqual(routes["same_provider"]["first_paired"], 4)
            served = routes["served_provider"]
            self.assertEqual(served["coverage_pct"], 50)
            self.assertEqual(served["first_paired"], 4)
            self.assertEqual(served["bias_s"], -1)
            self.assertEqual(served["first_bias_s"], -2)
            self.assertEqual(served["shadow_bias_s"], -12)
            self.assertEqual(served["queue_paired"], 0)

            with self.assertRaisesRegex(ValueError, "paired repetitions"):
                compare([base], [candidate], first=[first, first])
            fixture(first, 3, initial=["changed"])
            with self.assertRaisesRegex(ValueError, "Input mismatch"):
                compare([base], [candidate], first=[first])
            fixture(first, 3, first_s=2)
            with self.assertRaisesRegex(ValueError, "First formula"):
                compare([base], [candidate], first=[first])
            fixture(first, 3, first_s=3)
            for key in ("first_s", "served_shadow_s", "served_first_s", "served_s"):
                fixture(candidate, 5, **{key: None})
                with self.subTest(key=key), self.assertRaisesRegex(ValueError, "Different forecast coverage"):
                    compare([base], [candidate], first=[first])
