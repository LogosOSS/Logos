"""Timing inputs, deterministic workloads and honest outcome summaries."""

import json

import httpx
import pytest
from harness.gpusim.performance import load_timing_profile
from harness.stack.run_performance_benchmark import build_schedule, percentile, run_requests, summarize


def test_profile_covers_every_model_with_measured_lengths():
    profile = load_timing_profile()
    assert len(profile["models"]) == 5
    for model in profile["models"].values():
        assert model["sample_count"] >= 150
        assert min(model["output_token_samples"]) > 0
        assert model["cold_start_s"] > model["wake_s"]
    assert "Assumed" in profile["provenance"]["concurrency"]


@pytest.mark.parametrize("pattern", ["burst", "poisson", "sequential", "mixed"])
def test_workload_is_policy_independent_and_has_capacity_pressure(pattern):
    profile = load_timing_profile()
    run_id = 46963009930
    first = build_schedule(pattern, 250, run_id, 0.3, profile)
    assert first == build_schedule(pattern, 250, run_id, 0.3, profile)
    assert first != build_schedule(pattern, 250, run_id + 1, 0.3, profile)
    assert first != build_schedule(pattern, 250, run_id + (1 << 31), 0.3, profile)
    assert len(first) == 250
    assert len({r["model"] for r in first}) == 5
    assert all(r["body"]["stream"] for r in first)
    assert all(r["output_tokens"] == r["body"]["max_tokens"] for r in first)
    qwen = next(r for r in first if r["model"].startswith("Qwen/"))
    assert qwen["body"]["chat_template_kwargs"]["enable_thinking"] is False


def test_burst_keeps_long_measured_completions_inside_the_served_context():
    profile = load_timing_profile()
    schedule = build_schedule("burst", 25, 47404519186, 0.3, profile)
    phi = schedule[16]
    assert phi["model"] == "microsoft/Phi-4-reasoning"
    assert phi["output_tokens"] == phi["body"]["max_tokens"] == 32483
    assert phi["prompt_tokens"] in profile["models"][phi["model"]]["prompt_token_samples"]
    assert len(phi["body"]["messages"][0]["content"].split()) == phi["prompt_tokens"]
    assert phi["prompt_tokens"] + phi["output_tokens"] <= 32768


def test_failed_requests_do_not_become_success_latency_samples():
    results = [
        dict(ok=True, ttft_s=2, ttlt_s=5, time_to_outcome_s=6, arrival_lag_s=0),
        dict(ok=False, ttft_s=None, ttlt_s=None, time_to_outcome_s=100, arrival_lag_s=1),
    ]
    events = [
        dict(event="cold_load", at=1, model="a", node="n", gpu_devices=[0], memory=[dict(used_mb=10, total_mb=20)]),
        dict(event="wake", at=2, model="b", node="n", gpu_devices=[0], memory=[dict(used_mb=25, total_mb=20)]),
        dict(event="wake_rejected", at=3, model="c", node="n"),
    ]
    summary = summarize(results, events)
    assert summary["completed"] == 1
    assert summary["ttft_s_p99"] == 2
    assert summary["time_to_outcome_s_p99"] == 100
    assert summary["vram_violations"] == 1
    assert summary["wake_rejected"] == 1
    assert summary["lane_switches"] == 1
    assert percentile([], 0.99) is None


@pytest.mark.asyncio
@pytest.mark.parametrize("omit", [None, "text", "finish", "done"])
async def test_stream_requires_content_finish_reason_and_done(monkeypatch, omit):
    events = {
        "text": '{"choices":[{"delta":{"content":"hi"}}]}',
        "finish": '{"choices":[{"delta":{},"finish_reason":"stop"}]}',
        "done": "[DONE]",
    }

    def respond(request):
        assert json.loads(request.content)["stream"] is True
        body = "".join(f"data: {event}\n\n" for name, event in events.items() if name != omit)
        return httpx.Response(200, text=body)

    client = httpx.AsyncClient
    monkeypatch.setattr(httpx, "AsyncClient", lambda **kwargs: client(transport=httpx.MockTransport(respond), **kwargs))
    schedule = build_schedule("burst", 5, 42, 1, load_timing_profile())
    (result,) = await run_requests(schedule[:1], url="http://test", speed=1, timeout_s=5)
    assert result["ok"] is (omit is None)


def test_profile_rejects_invalid_rates(tmp_path):
    profile = load_timing_profile()
    next(iter(profile["models"].values()))["decode_tokens_s"] = 0
    path = tmp_path / "profile.json"
    path.write_text(json.dumps(profile))
    with pytest.raises(ValueError):
        load_timing_profile(path)
