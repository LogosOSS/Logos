"""Timing inputs, deterministic workloads and honest outcome summaries."""

import hashlib
import json

import httpx
import pytest
from harness.gpusim.performance import load_timing_profile
from harness.paper_workload import PAPER_CONTEXT, build_paper_schedule
from harness.stack.run_performance_benchmark import (
    _case_schedule,
    _parse_args,
    build_schedule,
    percentile,
    run_requests,
    served_context,
    summarize,
)


def test_paper_replay_preserves_the_offered_schedule_and_hashes_both_forms(tmp_path):
    profile = {"models": {model: {"pairs": [[30, 70], [60, 120]]} for model in PAPER_CONTEXT}}
    path = tmp_path / "pairs.json"
    path.write_text(json.dumps(profile))
    args = _parse_args(["--out", "a.json", "--paper-workload", str(path), "--seed", "42", "--seed", "43"])
    assert args.timeout_s * args.time_factor == 3600
    assert args.requests_per_pattern == 1500
    assert args.seed == [42, 43]
    assert args.paper_profile_sha256 == hashlib.sha256(path.read_bytes()).hexdigest()

    expected = build_paper_schedule("mixed", 42, profile)
    rows, hashes = _case_schedule(args, "mixed", 42, {})
    assert hashes == {
        "paper_schedule_sha256": hashlib.sha256(json.dumps(expected, sort_keys=True).encode()).hexdigest(),
        "workload_sha256": hashlib.sha256(json.dumps(rows, sort_keys=True).encode()).hexdigest(),
    }
    for row, original in zip(rows, expected, strict=True):
        body = row.pop("body")
        assert row == original
        assert len(body["messages"][0]["content"].split()) == row["prompt_tokens"]
        assert body["max_tokens"] == row["output_tokens"]
        assert body["model"] == row["model"] and body["stream"]
        if row["model"].startswith("Qwen/"):
            assert body["chat_template_kwargs"]["enable_thinking"] is False


@pytest.mark.parametrize(
    "flags", [[], ["--seed", "42", "--seed", "42"], ["--seed", "42", "--requests-per-pattern", "25"]]
)
def test_paper_replay_rejects_ambiguous_size_or_seed(flags, capsys):
    with pytest.raises(SystemExit):
        _parse_args(["--out", "a.json", "--paper-workload", "pairs.json", *flags])
    assert "--paper-workload requires" in capsys.readouterr().err


def test_paper_replay_rejects_incomplete_profiles_before_startup(tmp_path, capsys):
    path = tmp_path / "pairs.json"
    path.write_text('{"models": {}}')
    with pytest.raises(SystemExit):
        _parse_args(["--out", "a.json", "--paper-workload", str(path), "--seed", "42"])
    assert "invalid paper workload" in capsys.readouterr().err


def test_default_schedule_keeps_its_size_and_http_digest():
    args = _parse_args(["--out", "a.json"])
    assert args.requests_per_pattern == 250 and args.seed is None and args.timeout_s == 300
    profile = load_timing_profile()
    rows, hashes = _case_schedule(args, "burst", 42, profile)
    assert rows == build_schedule("burst", 250, 42, 0.3, profile)
    assert hashes == {"workload_sha256": hashlib.sha256(json.dumps(rows, sort_keys=True).encode()).hexdigest()}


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


@pytest.mark.parametrize("pattern", ["burst", "poisson", "sequential", "mixed"])
def test_every_request_fits_the_served_context(pattern):
    """A long reasoning output drawn next to a longer prompt must not overflow the lane."""
    profile = load_timing_profile()
    for run_id in range(47375582993, 47375582993 + 40):
        for request in build_schedule(pattern, 25, run_id, 0.3, profile):
            assert request["prompt_tokens"] + request["output_tokens"] <= served_context(request["model"])


def test_an_output_that_would_overflow_the_context_is_capped():
    # This run drew a 32,510-token output next to a 285-token prompt for a
    # 32,768-token model.
    request = build_schedule("burst", 25, 47375582993, 0.3, load_timing_profile())[2]
    assert request["model"] == "microsoft/Phi-4-reasoning"
    assert request["prompt_tokens"] == 285
    assert request["output_tokens"] == request["body"]["max_tokens"] == served_context(request["model"]) - 285


def test_burst_bounds_a_long_sample_without_changing_the_prompt():
    profile = load_timing_profile()
    request = build_schedule("burst", 25, 47404519186, 0.3, profile)[16]
    assert request["model"] == "microsoft/Phi-4-reasoning"
    assert request["prompt_tokens"] == len(request["body"]["messages"][0]["content"].split()) == 295
    assert request["output_tokens"] == request["body"]["max_tokens"] == 32473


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
    if omit is None:
        schedule[0]["context_limit"] = True
        (limited,) = await run_requests(schedule[:1], url="http://test", speed=1, timeout_s=5)
        assert not limited["ok"] and limited["ttft_s"] is not None


def test_profile_rejects_invalid_rates(tmp_path):
    profile = load_timing_profile()
    next(iter(profile["models"].values()))["decode_tokens_s"] = 0
    path = tmp_path / "profile.json"
    path.write_text(json.dumps(profile))
    with pytest.raises(ValueError):
        load_timing_profile(path)
