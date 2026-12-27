"""Conservation, timing and isolation checks without the research artifact."""

from types import SimpleNamespace
from unittest.mock import patch

import pytest

from benchmarks.residency_simulation import paper_runtime
from benchmarks.residency_simulation.paper_replay import compare_inputs
from benchmarks.residency_simulation.paper_simulation import DEADLINE, GPU_MB, Simulation, warmup
from e2e.harness.paper_workload import PAPER_CONTEXT


class IdlePlanner:
    _cycle_seconds = 10
    _cycle_count = 0

    def __init__(self, *args):
        self._demand_drain_tasks = {}

    async def _run_cycle(self):
        pass

    def _record_confirmed_action_state(self, *args):
        pass


class Profile(SimpleNamespace):
    __dataclass_fields__ = {}


MODEL = next(iter(PAPER_CONTEXT))


def simulator(*, kv_tokens=10000, seconds=0.1, awake=True):
    runtime = SimpleNamespace(
        demand=SimpleNamespace(DemandTracker=lambda: SimpleNamespace(record_request=lambda model: None)),
        models=SimpleNamespace(ModelProfile=Profile),
        planner=SimpleNamespace(CapacityPlanner=IdlePlanner, RESIDENCY_POLICIES=("simple",)),
    )
    config = dict(
        loaded_vram_mb=10_000,
        sleeping_residual_mb=1000,
        tensor_parallel_size=1,
        decode_s=[seconds] * 4,
        prefill_tokens_s=100,
        kv_tokens=kv_tokens,
        wake_from_sleep_time_s=2,
    )
    return Simulation(
        runtime,
        {"models": dict.fromkeys(PAPER_CONTEXT, config)},
        "simple",
        [[(m, (0,), m == MODEL and awake) for m in PAPER_CONTEXT], []],
    )


def job(i=0, output=5):
    return dict(index=i, arrival_s=0, model=MODEL, prompt_tokens=10, output_tokens=output, context_limit=False)


def action(op):
    return SimpleNamespace(action=op, provider_id=1, lane_id="warm-0", model_name=MODEL, params={})


def test_queue_time_and_first_content_share_dispatch_origin():
    sim = simulator()
    schedule = [job(), job(1)]
    rows, events = sim.run(schedule)
    assert events["queued"] == 1
    assert [r["ttft_s"] for r in rows] == pytest.approx([0.1, 0.2])
    assert [r["ttlt_s"] for r in rows] == pytest.approx([0.5, 0.6])
    assert "sent" not in schedule[0]
    sim.idle(90)
    assert sim.counts["cycles"] >= 9
    assert sim.get_total_depth_by_provider(1) == 0


def test_context_exhaustion_consumes_capacity_and_never_completes():
    rows, _ = simulator().run([dict(job(), context_limit=True)])
    assert not rows[0]["ok"]
    assert rows[0]["ttlt_s"] == pytest.approx(0.5)


def test_kv_pressure_preempts_then_recomputes_without_resetting_first_token():
    sim = simulator(kv_tokens=100)
    rows, events = sim.run([job(0, 75), job(1, 75)])
    assert events["preempt"] == 1
    assert [r["ttft_s"] for r in rows] == pytest.approx([0.1, 0.2])
    assert all(r["ok"] for r in rows)
    assert rows[1]["ttlt_s"] > rows[0]["ttlt_s"]
    assert sim.lanes[1, "warm-0"].usage == 0


def test_deadline_releases_running_and_queued_work():
    for awake in [True, False]:
        sim = simulator(seconds=1000, awake=awake)
        rows, counts = sim.run([job()])
        assert counts["timeout"] == 1 and not rows[0]["ok"]
        assert rows[0]["ttlt_s"] == DEADLINE
        assert (rows[0]["ttft_s"] is not None) == awake
        assert sim.get_total_depth_by_provider(1) == 0
        assert sim.get_inflight_request_count_by_model_name(MODEL, 1) == 0


def test_confirmed_sleep_wake_and_stop_account_for_the_correct_gpu():
    sim = simulator()
    free = sim.free(1)
    for op, delay, credit in [("sleep_l1", 1, 9000), ("wake", 2, 0), ("stop", 1, 10000)]:
        sim.planning = True
        sim.command_queue.append(action(op))
        sim._next_command()
        sim.idle(delay)
        assert sim.free(1) == [free[0] + credit, GPU_MB]


def test_busy_simple_victim_is_skipped():
    sim = simulator()

    def attempt():
        sim.command_queue.append(action("sleep_l1"))
        sim._next_command()

    sim.at(sim.now + 0.2, attempt)
    rows, counts = sim.run([job()])
    assert counts["stale_actions"] == 1 and rows[0]["ok"]


def test_warmup_accepts_only_last_pretraffic_state(tmp_path):
    path = tmp_path / "timeline.csv"
    path.write_text(
        "t_offset_s,provider_id,runtime_state,gpu_devices,model\n"
        "-2,2,sleeping,0,stale\n-1,2,loaded,1,a\n-1,1,sleeping,0,b\n0,2,running,0,leak\n"
    )
    assert warmup(path) == [[("b", (0,), False)], [("a", (1,), True)]]


def test_archive_mismatch_rejected_before_import(tmp_path):
    with patch.object(paper_runtime, "source_files", return_value={}):
        with pytest.raises(ValueError, match="Unexpected paper runtime"):
            with paper_runtime.historical_runtime(tmp_path):
                pytest.fail("unverified source loaded")


def test_offered_input_check_rejects_repeated_or_mismatched_assignments():
    assert compare_inputs([job()], [dict(job(1), arrival_s=0.25)]) == 0.25
    with pytest.raises(ValueError, match="repeated"):
        compare_inputs([job(), job(1)], [job(1), job(1)])
    with pytest.raises(ValueError, match="mismatch"):
        compare_inputs([job()], [dict(job(1), model="wrong")])
