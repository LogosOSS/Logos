"""Timing inputs, deterministic workloads and honest outcome summaries."""

import json

import httpx
import pytest
from harness.benchmark_topology import BENCHMARK_ENGINE_SPECS, BENCHMARK_MODELS_5, engine_vllm_overrides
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


@pytest.mark.parametrize("seed", [47054057585, 47306561029])
@pytest.mark.parametrize("pattern", ["burst", "poisson", "sequential", "mixed"])
def test_offered_requests_fit_the_simulated_lane_context(seed, pattern):
    profile = load_timing_profile()
    for request in build_schedule(pattern, 25, seed, 0.3, profile):
        body = request["body"]
        model = body["model"]
        prompt = sum(len(message["content"].split()) for message in body["messages"])
        output = body.get("max_completion_tokens", body["max_tokens"])
        assert prompt == request["prompt_tokens"]
        assert output == request["output_tokens"]
        assert prompt in profile["models"][model]["prompt_token_samples"]
        assert output in profile["models"][model]["output_token_samples"]
        assert prompt + output <= engine_vllm_overrides(model)["max_model_len"]


def test_can_sample_the_only_fitting_pair_at_the_exact_engine_limit(monkeypatch):
    model = BENCHMARK_MODELS_5[0]
    monkeypatch.setitem(BENCHMARK_ENGINE_SPECS[model]["spec"], "max_model_len", 29)
    profile = load_timing_profile()
    profile["models"][model].update(prompt_token_samples=[0, 19, 20], output_token_samples=[0, 10, 11])
    requests = build_schedule("mixed", 25, 42, 0.3, profile)
    assert {(r["prompt_tokens"], r["output_tokens"]) for r in requests if r["model"] == model} == {(19, 10)}


def test_resampling_a_prompt_preserves_the_decode_load_and_arrivals(monkeypatch):
    profile = load_timing_profile()
    model = BENCHMARK_MODELS_5[0]
    profile["models"][model].update(prompt_token_samples=[4, 7], output_token_samples=[3, 6])
    original = build_schedule("poisson", 100, 42, 0.3, profile)
    assert any(r["model"] == model and r["prompt_tokens"] + r["output_tokens"] > 10 for r in original)
    monkeypatch.setitem(BENCHMARK_ENGINE_SPECS[model]["spec"], "max_model_len", 10)
    constrained = build_schedule("poisson", 100, 42, 0.3, profile)
    for before, after in zip(original, constrained, strict=True):
        if before["model"] == model and before["prompt_tokens"] + before["output_tokens"] > 10:
            assert after["model"] == model
            assert after["arrival_s"] == before["arrival_s"]
            assert after["output_tokens"] == before["output_tokens"] == 6
            assert after["prompt_tokens"] == 4
        else:
            assert after == before


@pytest.mark.parametrize(("prompts", "outputs"), [([], [10]), ([9], []), ([20], [10])])
def test_impossible_profile_identifies_model_and_engine_limit(monkeypatch, prompts, outputs):
    model = BENCHMARK_MODELS_5[0]
    monkeypatch.setitem(BENCHMARK_ENGINE_SPECS[model]["spec"], "max_model_len", 29)
    profile = load_timing_profile()
    profile["models"][model].update(prompt_token_samples=prompts, output_token_samples=outputs)
    with pytest.raises(ValueError, match=rf"{model}.*29"):
        build_schedule("mixed", 25, 42, 0.3, profile)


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
