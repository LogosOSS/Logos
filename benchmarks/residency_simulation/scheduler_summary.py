"""Compare independent Go replays on identical workloads. The first variant is the reference."""

from __future__ import annotations

import argparse
import hashlib
import json
import math
import re
import statistics
from collections import Counter, defaultdict
from pathlib import Path

PATTERNS = ("burst", "poisson", "sequential", "mixed")
ACTIONS = ("add_lane", "wake_lane", "sleep_lane", "delete_lane")
JOB_FIELDS = ("model", "prompt_tokens", "output_tokens", "context_limit", "arrival_s")


def _counts(entries, path):
    counts = Counter(dict.fromkeys(ACTIONS, 0))
    for entry in entries.split():
        key, value = entry.split(":")
        if key not in ACTIONS or not value.isdigit():
            raise ValueError(f"Invalid command count in {path}")
        counts[key] += int(value)
    return counts


def _actions(path, workers, models):
    # The combined run.log repeats the same counters. Read only the single-seed log.
    log = path.read_text()
    nodes = re.findall(r"\bnode (\d+) map\[([^]]*)\]", log)
    if sorted(int(n) for n, _ in nodes) != list(range(1, workers + 1)) or log.count("PASS: TestPaperReplay ") != 1:
        raise ValueError(f"Incomplete or repeated replay log in {path}")
    counts = Counter()
    for _, entries in nodes:
        counts.update(_counts(entries, path))
    details = re.findall(r"\bcommands (\d+) M(\d+) map\[([^]]*)\]", log)
    if not details:
        return counts, None  # Older harnesses only issued per-node totals.
    expected = {(i, j) for i in range(1, workers + 1) for j in range(1, len(models) + 1)}
    by_model = defaultdict(Counter)
    for node, index, entries in details:
        pair = int(node), int(index)
        if pair not in expected:
            raise ValueError(f"Unexpected model command counts in {path}")
        expected.remove(pair)
        by_model[models[int(index) - 1]].update(_counts(entries, path))
    if expected or sum(by_model.values(), Counter()) != counts:
        raise ValueError(f"Incomplete or inconsistent model command counts in {path}")
    return counts, by_model


def _check_potential(job, row):
    draws = job.get("potential")
    for values in (draws, row.get("potential")):
        if (
            not isinstance(values, list)
            or len(values) != 4
            or any(type(v) not in (int, float) or not 0 < v < math.inf for v in values)
            or values != draws
        ):
            raise ValueError("Invalid or changed potential service times")
    # A timeout before admission has no draw. A timeout during prefill does.
    if row["ttft_s"] is None and "service_actual" not in row and "group" not in row:
        return
    group, actual = row.get("group", 0), row.get("service_actual")
    if type(group) is not int or not 0 <= group < len(draws):
        raise ValueError("Invalid service group")
    if type(actual) not in (int, float) or actual != draws[group]:
        raise ValueError("Invalid service group or selected service time")


def _check(jobs, rows, worker_feedback=False):
    pending = {j["index"]: j for j in jobs}
    if not pending or len(pending) != len(jobs) or any(type(i) is not int for i in pending):
        raise ValueError("Empty profile or invalid input IDs")
    for row in rows:
        if type(row.get("index")) is not int:
            raise ValueError("Missing or invalid job ID")
        job = pending.pop(row["index"], None)
        if job is None or any(row[k] != job[k] for k in JOB_FIELDS):
            raise ValueError("Unknown, repeated or changed replay job")
        if type(worker_feedback) is not bool or row.get("worker_feedback", False) is not worker_feedback:
            raise ValueError("Worker feedback mode mismatch")
        if "potential" in job or "potential" in row or "service_actual" in row or "group" in row:
            _check_potential(job, row)
        if "service_first_s" in job or "service_first_s" in row:
            draw, observed = job.get("service_first_s"), row.get("service_first_s")
            if any(type(t) not in (int, float) or not 0 < t < math.inf for t in (draw, observed)) or draw != observed:
                raise ValueError("Invalid or changed first-token service time")
        for k in ("arrival_s", "ttlt_s", "ttft_s", "queue_s", "estimate_s", "served_s"):
            value = row.get(k)
            if value is None and (k in ("estimate_s", "served_s") or (k == "ttft_s" and not row["ok"])):
                continue
            if type(value) not in (int, float) or not 0 <= value < math.inf:
                raise ValueError(f"Invalid {k}")
        first = row["ttft_s"] if row["ttft_s"] is not None else row["ttlt_s"]
        if type(row["ok"]) is not bool or not row["queue_s"] <= first <= row["ttlt_s"]:
            raise ValueError("Invalid response status or timing")
    if pending:
        raise ValueError(f"Missing {len(pending)} replay jobs")


def _percentiles(values):
    if len(values) < 2:
        return (values or [None]) * 99
    return statistics.quantiles(values, n=100, method="inclusive")


def _errors(rows, field):
    # Interrupted streams still have a measured first token. Zero is an unavailable estimate.
    errors = [r[field] - r["ttft_s"] for r in rows if (r.get(field) or 0) > 0 and r["ttft_s"] is not None]
    absolute = list(map(abs, errors))
    return {
        "paired": len(errors),
        "bias_s": statistics.fmean(errors) if errors else None,
        "mae_s": statistics.fmean(absolute) if errors else None,
        "abs_p50_s": statistics.median(absolute) if absolute else None,
        "abs_p95_s": _percentiles(absolute)[94],
    }


def _metrics(rows, elapsed):
    first = [r["ttft_s"] for r in rows if r["ok"]]
    p = _percentiles(first)
    waits = [r["queue_s"] for r in rows]
    q = _percentiles(waits)
    return {
        "submitted": len(rows),
        "completed": len(first),
        "failures": len(rows) - len(first),
        "timeouts": sum(r["ttlt_s"] == 3600 for r in rows),
        "p50": p[49],
        "p95": p[94],
        "p99": p[98],
        "max_ttft_s": max(first, default=None),
        "no_content": sum(r["ttft_s"] is None for r in rows),
        "queue_p95_s": q[94],
        "queue_p99_s": q[98],
        "queue_max_s": max(waits),
        "queue_over_600s": sum(wait > 600 for wait in waits),
        "within_1s_pct": 100 * sum(t <= 1 for t in first) / len(rows),
        "within_10s_pct": 100 * sum(t <= 10 for t in first) / len(rows),
        "within_600s_pct": 100 * sum(t <= 600 for t in first) / len(rows),
        "slow_or_failed_pct": 100 * (len(rows) - sum(t <= 100 for t in first)) / len(rows),
        "rps": len(first) / elapsed if elapsed else None,
        "estimate": _errors(rows, "estimate_s"),
        "served": _errors(rows, "served_s"),
    }


def _per_thousand(actions, submitted):
    return {key: value * 1000 / submitted for key, value in actions.items()}


def _worst(groups):
    values = list(groups.values())
    return {
        "within_10s_pct": min(g["within_10s_pct"] for g in values),
        "slow_or_failed_pct": max(g["slow_or_failed_pct"] for g in values),
        "p95": max((g["p95"] for g in values if g["p95"] is not None), default=None),
    }


def _variant(policy, directory):
    inputs, seeds = {}, {}
    actions, durations = Counter(), Counter()
    models, patterns = defaultdict(list), defaultdict(list)
    model_actions = defaultdict(Counter)
    have_details = True
    paths = sorted(directory.rglob(f"*-{policy}.in.json"))
    outputs = {p.with_name(p.name.removesuffix(".in.json") + ".out.json") for p in paths}
    if outputs != set(directory.rglob(f"*-{policy}.out.json")):
        raise ValueError(f"Unpaired input and output files in {directory}")
    for path in paths:
        data = json.loads(path.read_text())
        seed = data["seed"]
        stem = f"{seed}-{policy}"
        if type(seed) is not int or path.name != stem + ".in.json" or data.pop("policy") != policy or seed in inputs:
            raise ValueError(f"Duplicate or mislabeled seed in {path}")
        payload = json.dumps(data, sort_keys=True, allow_nan=False).encode()
        inputs[seed] = hashlib.sha256(payload).hexdigest()
        results = json.loads(path.with_name(stem + ".out.json").read_text())
        counts, details = _actions(path.with_name(stem + ".log"), len(data["initial"]), sorted(data["models"]))
        actions.update(counts)
        if details is None:
            have_details = False
        else:
            for model, counters in details.items():
                model_actions[model].update(counters)
        elapsed, jobs = 0.0, []
        for name, expected, rows in zip(PATTERNS, data["patterns"], results, strict=True):
            _check(expected, rows, data.get("worker_feedback", False))
            span = max(r["arrival_s"] + r["ttlt_s"] for r in rows) - min(r["arrival_s"] for r in rows)
            durations[name] += span
            elapsed += span
            for row in rows:
                # Retain only scored fields across large batches of seeds.
                job = {k: row.get(k) for k in ("ok", "ttft_s", "ttlt_s", "queue_s", "estimate_s", "served_s")}
                models[row["model"]].append(job)
                patterns[name].append(job)
                jobs.append(job)
        seeds[seed] = {**_metrics(jobs, elapsed), "actions": dict(counts)}
    if not inputs:
        raise ValueError(f"No {policy} inputs in {directory}")
    rows = [r for group in patterns.values() for r in group]
    # Stable ordinals avoid publishing model identifiers. Model RPS sums to pooled RPS.
    by_model = {}
    for i, model in enumerate(sorted(models), 1):
        stats = _metrics(models[model], durations.total())
        stats["actions"] = dict(model_actions[model]) if have_details else None
        stats["actions_per_1000"] = _per_thousand(model_actions[model], stats["submitted"]) if have_details else None
        by_model[f"M{i}"] = stats
    by_pattern = {name: _metrics(group, durations[name]) for name, group in patterns.items()}
    return inputs, {
        "policy": policy,
        "pooled": _metrics(rows, durations.total()),
        "actions": dict(actions),
        "actions_per_1000": _per_thousand(actions, len(rows)),
        "by_seed": seeds,
        "by_model": by_model,
        "by_pattern": by_pattern,
        "worst_model": _worst(by_model),
        "worst_pattern": _worst(by_pattern),
    }


def compare(variants):
    """Count strict wins over the first variant on seeds with both measurements."""
    if not variants:
        raise ValueError("Expected at least one variant")
    summaries, wins = {}, {}
    reference = None
    for label, (policy, directory) in variants.items():
        inputs, summary = _variant(policy, directory)
        if reference is None:
            reference = inputs
            baseline = summary["by_seed"]
        elif inputs.keys() != reference.keys():
            raise ValueError(f"Different seed sets for {label}")
        elif inputs != reference:
            raise ValueError(f"Different replay inputs for {label}")
        else:
            wins[label] = {}
            for key in (
                "p50",
                "p95",
                "p99",
                "within_1s_pct",
                "within_10s_pct",
                "within_600s_pct",
                "slow_or_failed_pct",
                "rps",
                "failures",
                "timeouts",
            ):
                higher = key.startswith("within_") or key == "rps"
                pairs = ((baseline[s][key], summary["by_seed"][s][key]) for s in reference)
                wins[label][key] = sum((b > a if higher else b < a) for a, b in pairs if None not in (a, b))
        summaries[label] = summary
    return {
        "reference": next(iter(variants)),
        "seed_count": len(reference),
        "definitions": {
            "ttft": "Successful jobs only for percentiles. Failures miss both the 10s and 100s thresholds.",
            "rps": "Completions divided by summed profile durations. Model rates share the pooled denominator.",
            "errors": "Positive estimate minus measured first token in seconds, including later interrupted streams.",
            "served": "Pre-admission estimate for the actual serving worker. Missing values are excluded.",
            "models": "M1 onwards in sorted model order. Each worst metric is selected independently.",
            "queue": "Seconds from submission to lease or timeout. Includes requests that never delivered content.",
        },
        "input_sha256_excluding_policy": reference,
        "variants": summaries,
        "better_seeds": wins,
    }


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--variant", action="append", required=True, metavar="LABEL=POLICY:DIRECTORY")
    parser.add_argument("--out", type=Path, help="Write JSON to this file instead of stdout")
    args = parser.parse_args(argv)
    variants = {}
    for value in args.variant:
        name, _, spec = value.partition("=")
        policy, _, folder = spec.partition(":")
        if not name or name in variants or policy not in ("simple", "demand", "lru") or not folder:
            parser.error("Use a unique label and LABEL=POLICY:DIRECTORY")
        variants[name] = policy, Path(folder)
    try:
        text = json.dumps(compare(variants), indent=2, allow_nan=False)
    except (OSError, KeyError, TypeError, ValueError) as error:
        parser.error(str(error))
    if args.out:
        args.out.write_text(text + "\n")
    else:
        print(text)


if __name__ == "__main__":
    main()
