import json
from shutil import copytree

import pytest

from benchmarks.residency_simulation.scheduler_summary import _check, compare, main


def _write(root, policy, seed, fast=10):
    folder = root / "runs" / str(seed)
    folder.mkdir(parents=True, exist_ok=True)
    stem = f"{seed}-{policy}"
    jobs = [
        {"index": i, "model": model, "arrival_s": 0, "prompt_tokens": 2, "output_tokens": 3, "context_limit": False}
        for i, model in enumerate(("small", "large"))
    ]
    data = {
        "policy": policy,
        "seed": seed,
        "initial": [[], []],
        "models": {"small": {}, "large": {}},
        "patterns": [jobs] * 4,
    }
    inputs = folder / f"{stem}.in.json"
    inputs.write_text(json.dumps(data))
    groups = []
    for i, first in enumerate((None, 4, 100, 101)):
        # Return jobs in completion order. An interrupted response may have delivered content.
        slow = dict(
            jobs[1], ttft_s=first, ttlt_s=first or 3600, queue_s=first or 3600, ok=i >= 2, estimate_s=10 if i < 2 else 0
        )
        quick = dict(jobs[0], ttft_s=fast, ttlt_s=20, queue_s=1, ok=True, estimate_s=8, served_s=9)
        groups.append([slow, quick])
    outputs = folder / f"{stem}.out.json"
    outputs.write_text(json.dumps(groups))
    log = folder / f"{stem}.log"
    log.write_text("node 1 map[wake_lane:2 sleep_lane:1]\nnode 2 map[wake_lane:1]\n--- PASS: TestPaperReplay (1.0s)\n")
    return inputs, outputs, log


def test_pooled_scheduler_summary(tmp_path):
    for seed in (42, 43):
        _write(tmp_path, "simple", seed)
        _write(tmp_path, "demand", seed, fast=5 if seed == 43 else 10)
    path = tmp_path / "summary.json"
    main(["--variant", f"base=simple:{tmp_path}", "--variant", f"next=demand:{tmp_path}", "--out", str(path)])
    report = json.loads(path.read_text())
    base = report["variants"]["base"]
    stats = base["pooled"]
    assert stats["submitted"] == 16 and stats["failures"] == 4 and stats["timeouts"] == 2
    assert stats["within_10s_pct"] == 50 and stats["slow_or_failed_pct"] == 37.5
    assert stats["within_1s_pct"] == 0 and stats["within_600s_pct"] == 75
    assert stats["p50"] == 10 and stats["p99"] == 101
    assert stats["rps"] == pytest.approx(6 / (3600 + 20 + 100 + 101))
    assert stats["estimate"] == pytest.approx(
        {"paired": 10, "bias_s": -0.4, "mae_s": 2.8, "abs_p50_s": 2, "abs_p95_s": 6}
    )
    assert stats["served"]["paired"] == 8
    assert base["by_seed"]["42"]["estimate"]["abs_p95_s"] == pytest.approx(5.2)
    assert base["worst_model"]["within_10s_pct"] == 0
    slow = base["by_model"]["M1"]
    assert slow["max_ttft_s"] == 101 and slow["no_content"] == 2
    assert slow["queue_over_600s"] == 2 and slow["queue_max_s"] == slow["queue_p99_s"] == 3600
    assert slow["actions"] is None
    assert base["by_pattern"]["burst"]["timeouts"] == 2
    assert base["actions"] == {"wake_lane": 6, "sleep_lane": 2, "add_lane": 0, "delete_lane": 0}
    assert report["better_seeds"]["next"]["p50"] == 1
    assert report["better_seeds"]["next"]["rps"] == 0


def test_model_counts_must_match_node_totals(tmp_path):
    _, _, log = _write(tmp_path, "demand", 42)
    log.write_text(
        log.read_text()
        + "commands 1 M1 map[wake_lane:2]\ncommands 1 M2 map[sleep_lane:1]\n"
        + "commands 2 M1 map[]\ncommands 2 M2 map[wake_lane:1]\n"
    )
    variant = {"test": ("demand", tmp_path)}
    models = compare(variant)["variants"]["test"]["by_model"]
    assert models["M1"]["actions"]["wake_lane"] == 2
    assert models["M2"]["actions"]["wake_lane"] == 1
    assert models["M2"]["actions_per_1000"]["wake_lane"] == 250
    log.write_text(log.read_text().replace("M2 map[wake_lane:1]", "M2 map[wake_lane:2]"))
    with pytest.raises(ValueError, match="inconsistent"):
        compare(variant)


def test_summary_requires_requested_feedback_mode(tmp_path):
    inputs, outputs, _ = _write(tmp_path, "demand", 42)
    variant = {"test": ("demand", tmp_path)}
    data = json.loads(inputs.read_text())
    inputs.write_text(json.dumps(dict(data, worker_feedback=True)))
    with pytest.raises(ValueError, match="feedback mode"):
        compare(variant)
    groups = json.loads(outputs.read_text())
    for group in groups:
        for row in group:
            row["worker_feedback"] = True
    outputs.write_text(json.dumps(groups))
    assert compare(variant)["variants"]["test"]["pooled"]["submitted"] == 8
    inputs.write_text(json.dumps(data))
    with pytest.raises(ValueError, match="feedback mode"):
        compare(variant)


def test_service_draw_survives_queueing_and_interruption(tmp_path):
    inputs, outputs, _ = _write(tmp_path, "demand", 42)
    job = json.loads(inputs.read_text())["patterns"][0][0]
    row = json.loads(outputs.read_text())[0][1]
    draws = [0.1, 0.2, 0.3, 0.4]
    sampled = dict(job, potential=draws)
    measured = dict(row, potential=draws, service_actual=0.1)
    _check([sampled], [measured])  # Group zero is omitted.
    _check([sampled], [dict(measured, group=3, service_actual=0.4, ok=False)])
    timeout = dict(row, potential=draws, ok=False, ttft_s=None, ttlt_s=3600)
    _check([sampled], [timeout])
    _check([sampled], [dict(timeout, group=1, service_actual=0.2)])
    for request, response in (
        (sampled, row),
        (job, measured),
        (sampled, dict(row, potential=draws)),
        (sampled, dict(measured, potential=[0.1, 0.2, 0.3, 0.5])),
        (sampled, dict(measured, group=-1, service_actual=0.4)),
        (sampled, dict(measured, group=4)),
        (sampled, dict(measured, group=False)),
        (sampled, dict(measured, group=1)),
        (sampled, dict(timeout, group=1, service_actual=0.3)),
    ):
        with pytest.raises(ValueError, match="service"):
            _check([request], [response])


@pytest.mark.parametrize(
    "problem", ("missing", "duplicate", "null ID", "changed", "different seed", "same seed", "log", "orphan")
)
def test_rejects_unpaired_results(tmp_path, problem):
    inputs, outputs, log = _write(tmp_path, "demand", 42)
    _write(tmp_path, "simple", 43 if problem == "different seed" else 42)
    if problem == "same seed":
        copytree(inputs.parent, tmp_path / "repeat")
    if problem == "changed":
        data = json.loads(inputs.read_text())
        data["initial"][0].append({"awake": True})
        inputs.write_text(json.dumps(data))
    if problem in ("missing", "duplicate"):
        rows = json.loads(outputs.read_text())
        rows[0].pop()
        if problem == "duplicate":
            rows[0].append(rows[0][0])
        outputs.write_text(json.dumps(rows))
    if problem == "null ID":
        rows = json.loads(outputs.read_text())
        rows[0][0]["index"] = None
        outputs.write_text(json.dumps(rows))
    if problem == "orphan":
        inputs.unlink()
    if problem == "log":
        log.write_text("PASS")
    with pytest.raises(ValueError):
        compare({"base": ("simple", tmp_path), "next": ("demand", tmp_path)})


def test_timeouts_without_tokens_are_not_forecast_samples(tmp_path):
    _, outputs, _ = _write(tmp_path, "demand", 42)
    rows = json.loads(outputs.read_text())
    for group in rows:
        for row in group:
            row.update(ok=False, ttlt_s=3600, ttft_s=None)
    outputs.write_text(json.dumps(rows))
    stats = compare({"test": ("demand", tmp_path)})["variants"]["test"]["pooled"]
    assert stats["p95"] is None and stats["timeouts"] == 8
    assert stats["rps"] == 0 and stats["slow_or_failed_pct"] == 100
    assert stats["estimate"]["paired"] == 0 and stats["estimate"]["mae_s"] is None
