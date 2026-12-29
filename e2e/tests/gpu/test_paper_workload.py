"""Reproducibility checks for the paper's offered traffic."""

import hashlib
from collections import Counter

import pytest
from harness.paper_workload import PAPER_CONTEXT, build_paper_schedule


def _profile(*pairs):
    return {"models": {model: {"pairs": list(pairs)} for model in PAPER_CONTEXT}}


@pytest.mark.parametrize(
    "seed, digest, poisson_end, mixed_poisson_end",
    [
        (42, "493f7b230ed7e729e527c7ddc5fb775af783faee670b345bee481df4f65d9bc1", 5046.142480229, 5022.220919522),
        (43, "9732b92fa855437ce3b2f0aa517fcfef9c36ac0368e98a956719d98dd9667a84", 5068.228974224, 4927.716391299),
        (44, "ff15aee7bf81798ac59906c9ccee07413e85ffebc1a358b465741fbce98c305b", 4996.666667, 4820.994806973),
    ],
)
def test_paper_assignment_and_arrival_streams(seed, digest, poisson_end, mixed_poisson_end):
    # Digests cover the v3 model column in ascending request ID order, joined
    # with newlines. Expected times are scheduled offsets before client jitter.
    profile = _profile([100, 25], [250, 500])
    arrivals = {}
    lengths = set()
    for pattern in ("burst", "sequential", "poisson", "mixed"):
        rows = build_paper_schedule(pattern, seed, profile)
        assert rows == sorted(rows, key=lambda row: (row["arrival_s"], row["index"]))
        rows.sort(key=lambda row: row["index"])
        assert [row["index"] for row in rows] == list(range(1500))
        models = [row["model"] for row in rows]
        assert Counter(models) == {model: 300 for model in PAPER_CONTEXT}
        assert hashlib.sha256("\n".join(models).encode()).hexdigest() == digest
        arrivals[pattern] = [row["arrival_s"] for row in rows]
        lengths.add(tuple((row["prompt_tokens"], row["output_tokens"]) for row in rows))

    assert len(lengths) == 1
    assert set(lengths.pop()) == {(100, 25), (250, 500)}
    assert arrivals["burst"] == pytest.approx([(i // 5) * 5 / 0.3 for i in range(1500)])
    assert arrivals["sequential"] == pytest.approx([i / 0.3 for i in range(1500)])
    assert arrivals["poisson"][0] == 0
    assert arrivals["poisson"][-1] == pytest.approx(poisson_end, abs=1e-8)
    mixed = arrivals["mixed"]
    assert mixed[:500] == pytest.approx([(i // 5) * 50 for i in range(500)])
    assert mixed[500] == pytest.approx(1666.666667, abs=1e-8)
    assert mixed[999] == pytest.approx(mixed_poisson_end, abs=1e-8)
    assert mixed[1000:] == pytest.approx([i * 10 for i in range(500)])


def test_poisson_earliest_send_does_not_shift_subsequent_draws():
    rows = build_paper_schedule("poisson", 42, _profile([120, 10]))
    assert [r["arrival_s"] for r in rows[:4]] == pytest.approx([0, 3.333333, 6.666667, 19.979890533], abs=1e-8)


def test_profile_sample_count_and_rate_do_not_change_pair_draws():
    a = [50, 20]
    b = [400, 900]
    first = build_paper_schedule("sequential", 42, _profile(a, b))
    second = build_paper_schedule("sequential", 42, _profile(a, a, b, b), rate=0.6)
    assert [{**row, "arrival_s": row["arrival_s"] / 2} for row in first] == second


@pytest.mark.parametrize("extra", [-1, 0, 1])
def test_exhausted_context_preserves_all_generated_work(extra):
    profile = {"models": {model: {"pairs": [[100, limit - 100 + extra]]} for model, limit in PAPER_CONTEXT.items()}}
    for row in build_paper_schedule("burst", 44, profile):
        assert row["context_limit"] is (extra >= 0)
        assert row["output_tokens"] + 100 == PAPER_CONTEXT[row["model"]] + min(0, extra)


@pytest.mark.parametrize("rate", [0.0, -0.5, float("inf"), float("nan")])
def test_invalid_offered_rate(rate):
    with pytest.raises(ValueError, match="rate"):
        build_paper_schedule("mixed", 42, _profile([100, 10]), rate=rate)


@pytest.mark.parametrize("pairs", [[], [[0, 10]], [[100, 0]], [[300_000, 10]]])
def test_invalid_length_samples(pairs):
    with pytest.raises(ValueError, match="token"):
        build_paper_schedule("burst", 42, _profile(*pairs))


def test_control_lengths_follow_request_order_before_mixed_arrival_sort():
    profile = _profile([30, 60])
    baseline = build_paper_schedule("sequential", 42, profile)
    rows = [[r["model"], 80, r["index"] + 1] for r in baseline]
    rows[500][2] = None
    profile["control_lengths"] = {"42": {"mixed": rows}}
    for job in build_paper_schedule("mixed", 42, profile):
        if job["index"] == 500:
            assert job["context_limit"]
        else:
            assert job["output_tokens"] == job["index"] + 1
    with pytest.raises(ValueError, match="incomplete control"):
        build_paper_schedule("mixed", 43, profile)
    rows[0][0] = "wrong"
    with pytest.raises(ValueError, match="Invalid control"):
        build_paper_schedule("mixed", 42, profile)
