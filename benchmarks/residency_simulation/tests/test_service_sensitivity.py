"""Regression tests for the optional service-time profile."""

from copy import deepcopy
from unittest import TestCase

from benchmarks.residency_simulation.scheduler_summary import _check
from benchmarks.residency_simulation.service_sensitivity import _fit, _idle_samples, sample_service


class ServiceSensitivityTest(TestCase):
    def test_idle_samples_bracket_dispatch_on_one_process_in_seconds(self):
        def status(t, node, pid, state):
            return dict(
                model="A",
                node=node,
                lane_id="a",
                pid=pid,
                t_utc_epoch=t,
                runtime_state=state,
                active_requests=int(state == "running"),
                transition="",
                queue_waiting=0,
            )

        job = dict(
            model="A",
            status_code="200",
            error="",
            warmth_state="0",
            prompt_tokens="80",
            sent_at="1970-01-01T00:00:10Z",
            tpot_ms="10",
            ttft_ms="125",
        )
        before = status(9, "first", 1, "loaded")
        other = status(9.9, "second", 1, "running")
        after = status(11, "first", 1, "running")
        self.assertEqual(list(_idle_samples([before, other, after], [job])), [("A", 80, 0.125)])
        for updates in (dict(pid=2), dict(node="second"), dict(t_utc_epoch=14), dict(queue_waiting=1)):
            self.assertEqual(list(_idle_samples([before, {**after, **updates}], [job])), [])

    def test_draws_are_paired_and_independent_of_output(self):
        profile = {"A": _fit([(100, 0.2), (125, 0.21), (140, 0.32), (200, 0.3)])}
        a = dict(seed=42, policy="simple", patterns=[[dict(model="A", prompt_tokens=128, output_tokens=1)]])
        b = deepcopy(a)
        b["policy"] = "demand"
        b["patterns"][0][0]["output_tokens"] = 200
        sample_service(a, profile)
        sample_service(b, profile)
        first = a["patterns"][0][0]["service_first_s"]
        self.assertGreater(first, 0)
        self.assertEqual(first, b["patterns"][0][0]["service_first_s"])
        b["seed"] += 1
        sample_service(b, profile)
        self.assertNotEqual(first, b["patterns"][0][0]["service_first_s"])

    def test_report_rejects_missing_extra_and_changed_service_draws(self):
        job = dict(index=1, model="A", arrival_s=0, prompt_tokens=80, output_tokens=2, context_limit=False)
        row = dict(job, ok=True, ttft_s=0.25, ttlt_s=0.5, queue_s=0)
        sampled = dict(job, service_first_s=0.25)
        _check([job], [row])
        _check([sampled], [dict(row, service_first_s=0.25)])
        for request, response in (
            (sampled, row),
            (job, dict(row, service_first_s=0.25)),
            (sampled, dict(row, service_first_s=0.5)),
            (dict(job, service_first_s=0), dict(row, service_first_s=0)),
        ):
            with self.assertRaisesRegex(ValueError, "service time"):
                _check([request], [response])
