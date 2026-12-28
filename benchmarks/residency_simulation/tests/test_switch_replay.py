import io
import json
import tempfile
import unittest
from contextlib import redirect_stderr
from pathlib import Path

from benchmarks.residency_simulation.switch_replay import _small, _thin_wide, _without_sleep, main, prepare


class SwitchReplayTest(unittest.TestCase):
    def test_rare_load_samples_wide_requests_without_changing_other_arrivals(self):
        source = _small(8, 24, 2)
        source["models"]["B"]["tensor_parallel_size"] = 2
        thin = _thin_wide(source)
        self.assertEqual(thin["patterns"], _thin_wide({**source, "policy": "simple"})["patterns"])
        for before, after in zip(source["patterns"], thin["patterns"], strict=True):
            self.assertEqual([r for r in after if r["model"] == "A"], [r for r in before if r["model"] == "A"])
            self.assertEqual(sum(r["model"] == "B" for r in after), sum(r["model"] == "B" for r in before) // 4)
            self.assertEqual(after, [before[r["index"]] for r in after])

    def test_seed_controls_identical_offers_and_rotates_the_starting_model(self):
        simple, demand = prepare([9], None, 25, 2)
        self.assertEqual(simple["policy"], "simple")
        self.assertEqual(demand["policy"], "demand")
        self.assertEqual({**simple, "policy": "demand"}, demand)
        self.assertEqual(simple, {**_small(9, 25, 2), "policy": "simple"})
        self.assertNotEqual(simple["initial"], _small(10, 25, 2)["initial"])
        self.assertEqual(len(simple["patterns"]), 4)
        for pattern in simple["patterns"]:
            self.assertEqual({job["model"] for job in pattern}, {"A", "B"})
            times = [job["arrival_s"] for job in pattern]
            self.assertEqual(times, sorted(times))
            self.assertEqual(len(set(times)), 120)
            for job in pattern:
                self.assertLessEqual(job["prompt_tokens"] + job["output_tokens"], 4096)
        burst = simple["patterns"][0]
        self.assertEqual([job["model"] for job in burst[:8]], list("BAAAAAAB"))
        self.assertLess(burst[1]["arrival_s"], burst[0]["output_tokens"] * 0.05)

    def test_a_switch_needs_free_memory_and_direction_specific_delays(self):
        data = _small(8, 24, 2)
        a, b = data["models"].values()
        self.assertGreater(a["loaded_vram_mb"] + b["loaded_vram_mb"], data["gpu_memory_mb"])
        self.assertEqual(a["unload_time_s"] + b["cold_load_time_s"], 38)
        self.assertEqual(b["unload_time_s"] + a["cold_load_time_s"], 27)
        for p in (a, b):
            self.assertEqual((p["wake_from_sleep_time_s"], p["sleeping_residual_mb"]), (0, 0))
            self.assertLess(p["loaded_vram_mb"], data["gpu_memory_mb"])

    def test_converting_an_archived_placement_drops_standby_and_preserves_input(self):
        source = _small(8, 24, 2)
        source["initial"][0].append({"model": "B", "devices": "0", "awake": False})
        source["models"]["B"].update(wake_from_sleep_time_s=2, sleeping_residual_mb=100)
        converted = _without_sleep(source, 5)
        self.assertTrue(converted["no_sleep"])
        self.assertEqual(len(converted["initial"][0]), 1)
        self.assertEqual(len(source["initial"][0]), 2)
        self.assertEqual(converted["patterns"], source["patterns"])
        self.assertEqual(converted["models"]["B"]["cold_load_time_s"], 36)
        self.assertEqual(converted["models"]["B"]["unload_time_s"], 5)
        self.assertEqual(converted["models"]["B"]["wake_from_sleep_time_s"], 0)
        self.assertEqual(source["models"]["B"]["wake_from_sleep_time_s"], 2)

    def test_cli_writes_both_policies_and_rejects_bad_durations(self):
        with tempfile.TemporaryDirectory() as tmp:
            args = ["--out", tmp, "--load", "25", "--seed", "8", "--unload"]
            main([*args, "2"])
            for policy in ("demand", "simple"):
                self.assertEqual(json.loads((Path(tmp) / f"8-{policy}.in.json").read_text())["policy"], policy)
            for value in ("0", "nan", "inf", "-1"):
                with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    main([*args, value])
