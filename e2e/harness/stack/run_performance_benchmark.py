"""Fresh-stack synthetic policy comparison using real HTTP streaming and worker processes."""

from __future__ import annotations

import argparse
import asyncio
import csv
import hashlib
import json
import math
import os
import random
import subprocess
import tempfile
import time
from collections import Counter
from pathlib import Path
from typing import Any

import httpx
from harness.benchmark_topology import (
    BENCHMARK_ENGINE_SPECS,
    BENCHMARK_MODEL_PROFILES,
    BENCHMARK_MODELS_5,
    BENCHMARK_REQUEST_TEMPLATES,
    BENCHMARK_TRAFFIC_PATTERNS,
)
from harness.clients.admin import AdminClient
from harness.gpusim.aisim import AISIM_VERSION
from harness.gpusim.performance import DEFAULT_PROFILE, load_timing_profile
from harness.paper_workload import PAPER_CONTEXT, PAPER_REQUESTS, build_paper_schedule, validate_paper_profile
from harness.sim_report import git_head_sha
from harness.stack import compose
from harness.stack.bootstrap_benchmark import bootstrap
from harness.workload import stable_pattern_seed

POLICIES = ("demand", "lru", "simple")
PAPER_SCOPE = (
    "Paper inputs use reconstructed arrivals and joint synthetic token draws. "
    "Each case starts a fresh stack with AISim lane timings. No timing parity with the paper is implied. "
    "Scheduled context exhaustion is an incomplete response. The deadline is in simulated seconds."
)


def served_context(model: str) -> int:
    """Context window a benchmark lane serves: its engine pin, else its calibrated profile."""
    spec = (BENCHMARK_ENGINE_SPECS.get(model) or {}).get("spec") or {}
    return int(spec.get("max_model_len") or BENCHMARK_MODEL_PROFILES[model]["max_context_length"])


def _request_body(model: str, prompt_tokens: int, output_tokens: int) -> dict:
    return {
        "model": model,
        "messages": [{"role": "user", "content": " ".join(["synthetic"] * prompt_tokens)}],
        "max_tokens": output_tokens,
        "stream": True,
        "stream_options": {"include_usage": True},
        **BENCHMARK_REQUEST_TEMPLATES.get(model, {}),
    }


def build_schedule(pattern: str, n: int, seed: int, rate: float, profile: dict) -> list[dict]:
    """Construct one reproducible offered workload, independent of policy and time factor."""
    if pattern not in BENCHMARK_TRAFFIC_PATTERNS or n < 5 or not math.isfinite(rate) or rate <= 0:
        raise ValueError("invalid pattern, request count or arrival rate")
    # Keep the entire run ID while preserving the original per-pattern schedules for small seeds.
    rng = random.Random(seed ^ stable_pattern_seed(0, pattern))
    models = list(BENCHMARK_MODELS_5)
    assignments = [models[i % len(models)] for i in range(n)]
    if pattern == "sequential":
        assignments.sort(key=models.index)
    else:
        rng.shuffle(assignments)
    out = []
    at = 0.0
    for index, model in enumerate(assignments):
        if pattern == "burst":
            at = (index // 50) * 50 / rate
        elif pattern == "poisson":
            at += rng.expovariate(rate)
        elif pattern == "sequential":
            at = index / rate
        elif index >= n // 2:
            at += rng.expovariate(rate)
        values = profile["models"][model]
        prompt_tokens = rng.choice(values["prompt_token_samples"])
        # Prompt and output lengths are drawn independently, but an observed
        # output that ran to the end of the context only fit next to its own
        # prompt. The lane refuses a request beyond its context, as vLLM does,
        # so the output is capped at what remains next to the drawn prompt.
        output_tokens = min(rng.choice(values["output_token_samples"]), served_context(model) - prompt_tokens)
        out.append(
            {
                "index": index,
                "model": model,
                "arrival_s": at,
                "body": _request_body(model, prompt_tokens, output_tokens),
                "prompt_tokens": prompt_tokens,
                "output_tokens": output_tokens,
            }
        )
    return out


def _case_schedule(args: argparse.Namespace, pattern: str, seed: int, profile: dict) -> tuple[list[dict], dict]:
    digests = {}
    if args.paper_workload is None:
        schedule = build_schedule(pattern, args.requests_per_pattern, seed, args.rate, profile)
    else:
        schedule = build_paper_schedule(pattern, seed, args.paper_workload, args.rate)
        digests["paper_schedule_sha256"] = hashlib.sha256(json.dumps(schedule, sort_keys=True).encode()).hexdigest()
        for row in schedule:
            row["body"] = _request_body(row["model"], row["prompt_tokens"], row["output_tokens"])
    digests["workload_sha256"] = hashlib.sha256(json.dumps(schedule, sort_keys=True).encode()).hexdigest()
    return schedule, digests


def percentile(values: list[float], q: float) -> float | None:
    """Nearest-rank percentile; missing outcomes never become zero latency."""
    if not values:
        return None
    return sorted(values)[max(0, math.ceil(q * len(values)) - 1)]


async def run_requests(schedule: list[dict], *, url: str, speed: float, timeout_s: float) -> list[dict]:
    async with httpx.AsyncClient(
        base_url=url,
        timeout=timeout_s,
        limits=httpx.Limits(max_connections=len(schedule), max_keepalive_connections=100),
    ) as client:
        origin = time.monotonic()
        completed = 0

        async def one(spec: dict) -> dict:
            nonlocal completed
            await asyncio.sleep(max(0, spec["arrival_s"] / speed - (time.monotonic() - origin)))
            started = time.monotonic()
            result = {k: spec[k] for k in ("index", "model", "arrival_s", "prompt_tokens", "output_tokens")}
            if "context_limit" in spec:
                result["context_limit"] = spec["context_limit"]
            result.update(
                ok=False,
                status=0,
                ttft_s=None,
                ttlt_s=None,
                arrival_lag_s=max(0, (started - origin) * speed - spec["arrival_s"]),
            )
            terminal = False
            finished = False
            try:
                async with asyncio.timeout(timeout_s):
                    async with client.stream(
                        "POST",
                        "/v1/chat/completions",
                        headers={"Authorization": f"Bearer {compose.DEVELOPER_KEY}"},
                        json=spec["body"],
                    ) as response:
                        result["status"] = response.status_code
                        if response.status_code != 200:
                            result["error"] = (await response.aread()).decode(errors="replace")[:300]
                        else:
                            async for line in response.aiter_lines():
                                if not line.startswith("data:"):
                                    continue
                                payload = line[5:].strip()
                                if payload == "[DONE]":
                                    terminal = True
                                    break
                                chunk = json.loads(payload)
                                if chunk.get("error"):
                                    result["error"] = str(chunk["error"])[:300]
                                    break
                                for choice in chunk.get("choices", []):
                                    text = (choice.get("delta") or {}).get("content")
                                    if text:
                                        now = (time.monotonic() - started) * speed
                                        if result["ttft_s"] is None:
                                            result["ttft_s"] = now
                                        result["ttlt_s"] = now
                                    if choice.get("finish_reason"):
                                        finished = True
                                if chunk.get("usage"):
                                    result["reported_completion_tokens"] = chunk["usage"].get("completion_tokens")
                result["ok"] = terminal and finished and result["ttft_s"] is not None
                if result["ok"] and spec.get("context_limit"):
                    result.update(ok=False, error="Simulated context exhaustion")
            except Exception as exc:
                result["error"] = f"{type(exc).__name__}: {exc}"[:300]
            result["time_to_outcome_s"] = (time.monotonic() - started) * speed
            completed += 1
            if completed % 50 == 0 or completed == len(schedule):
                print(f"  outcomes {completed}/{len(schedule)} ({time.monotonic() - origin:.1f}s wall)", flush=True)
            return result

        return list(await asyncio.gather(*(one(spec) for spec in schedule)))


def summarize(results: list[dict], events: list[dict]) -> dict[str, Any]:
    good = [r for r in results if r["ok"]]
    summary = {"submitted": len(results), "completed": len(good), "failures": len(results) - len(good)}
    if any("context_limit" in r for r in results):
        summary["context_exhausted"] = sum(r.get("error") == "Simulated context exhaustion" for r in results)
        summary["unexpected_failures"] = summary["failures"] - summary["context_exhausted"]
    for metric in ("ttft_s", "ttlt_s", "time_to_outcome_s"):
        samples = results if metric == "time_to_outcome_s" else good
        for name, q in [("p50", 0.5), ("p95", 0.95), ("p99", 0.99)]:
            summary[f"{metric}_{name}"] = percentile([r[metric] for r in samples if r[metric] is not None], q)
    counts = Counter(e["event"] for e in events)
    summary.update({key: counts[key] for key in ("cold_load", "sleep", "wake", "wake_rejected", "stop")})
    scheduled_models = {r["model"] for r in results if "model" in r}
    live_models = {
        e["model"]
        for e in events
        if e["event"] == "aisim_ready" and e.get("engine") == "aisim-core" and e.get("version") == AISIM_VERSION
    }
    summary["models_without_aisim"] = sorted(scheduled_models - live_models)
    memory = [d for event in events for d in event.get("memory", [])]
    summary["vram_observations"] = len(memory)
    summary["vram_violations"] = sum(d["used_mb"] > d["total_mb"] + 0.01 or d["used_mb"] < 0 for d in memory)
    last: dict[tuple, str] = {}
    switches = 0
    for event in sorted(events, key=lambda e: e["at"]):
        if event["event"] not in {"cold_load", "wake"}:
            continue
        for gpu in event.get("gpu_devices", []):
            key = (event["node"], gpu)
            switches += key in last and last[key] != event["model"]
            last[key] = event["model"]
    summary["lane_switches"] = switches
    summary["max_arrival_lag_s"] = max((r["arrival_lag_s"] for r in results), default=0)
    return summary


def write_outputs(path: Path, payload: dict) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    expected = payload.get("expected_cases", [])
    actual = {(case["policy"], case["pattern"], case["seed"]) for case in payload["cases"]}
    payload["matrix_complete"] = bool(expected) and actual == {tuple(item) for item in expected}
    payload["verdict"] = (
        "PASS"
        if payload["matrix_complete"]
        and all(
            not c["summary"].get("unexpected_failures", c["summary"]["failures"])
            and not c["summary"]["vram_violations"]
            and c["summary"]["vram_observations"] > 0
            and not c["summary"]["models_without_aisim"]
            for c in payload["cases"]
        )
        else "INCOMPLETE_OR_FAILED"
    )
    path.write_text(json.dumps(payload, indent=2) + "\n")
    rows = [
        {"policy": c["policy"], "pattern": c["pattern"], "seed": c["seed"], **c["summary"]} for c in payload["cases"]
    ]
    if rows:
        with path.with_suffix(".csv").open("w", newline="") as output:
            writer = csv.DictWriter(output, fieldnames=list(rows[0]))
            writer.writeheader()
            writer.writerows(rows)
    lines = [
        "# Synthetic residency performance",
        "",
        f"The Logos orchestrator and workers drive AISim's vLLM scheduler (aisim-core {AISIM_VERSION}).",
        "No GPU performance or energy claim. Latencies below are wall seconds multiplied by the time factor.",
        f"The `{payload['timing_profile']}` calibration profile runs at a {payload['time_factor']}x time factor.",
        *([PAPER_SCOPE] if "paper_workload" in payload else []),
        "",
        "| Policy | Pattern | Seed | Completion | TTFT p50/p95 | TTLT p50/p95 | "
        "Cold | Sleep | Wake | 507 | VRAM violations |",
        "| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |",
    ]

    def fmt(value):
        return "n/a" if value is None else f"{value:.2f}"

    for case in payload["cases"]:
        s = case["summary"]
        lines.append(
            f"| {case['policy']} | {case['pattern']} | {case['seed']} | {s['completed']}/{s['submitted']} | "
            f"{fmt(s['ttft_s_p50'])}/{fmt(s['ttft_s_p95'])} | {fmt(s['ttlt_s_p50'])}/{fmt(s['ttlt_s_p95'])} | "
            f"{s['cold_load']} | {s['sleep']} | {s['wake']} | {s['wake_rejected']} | {s['vram_violations']} |"
        )
    path.with_suffix(".md").write_text("\n".join(lines) + "\n")


def configure(*, project: str, speed: float, local_images: bool) -> None:
    if not project.startswith("logos-e2e-perf-"):
        raise ValueError("use an isolated project name beginning logos-e2e-perf-")
    os.environ.update(
        E2E_COMPOSE_PROJECT=project,
        E2E_BENCHMARK_TOPOLOGY="1",
        E2E_PERFORMANCE_OVERLAY=str(Path(__file__).with_name("docker-compose.performance.yaml")),
        E2E_PERF_TIME_FACTOR=str(speed),
        E2E_PERF_CYCLE_S=str(10 / speed),
        E2E_PERF_TENURE_S=str(5 / speed),
        E2E_PERF_COLD_TENURE_S=str(15 / speed),
        E2E_PERF_WAKE_BACKOFF_S=str(15 / speed),
        E2E_PERF_LOAD_BACKOFF_S=str(120 / speed),
        E2E_PERF_IDLE_S=str(60 / speed),
    )
    images = "logos-e2e-bench" if local_images else os.environ.get("E2E_PERF_IMAGE_PROJECT", project)
    for env, service in [
        ("DB", "logos-db"),
        ("MIGRATE", "migrate"),
        ("GATEWAY", "logos-gateway"),
        ("ORCHESTRATOR", "logos-orchestrator"),
        ("NODE_A", "node-ada-a"),
        ("NODE_B", "node-ada-b"),
    ]:
        os.environ.setdefault(f"E2E_PERF_{env}_IMAGE", f"{images}-{service}")
    compose._ACTIVE_BENCHMARK_TOPOLOGY = True
    compose.NODE_SERVICES = compose.BENCHMARK_NODE_SERVICES


def _lane_binary(directory: Path) -> Path:
    supplied = os.environ.get("E2E_AISIM_LANE_BINARY")
    if supplied:
        binary = Path(supplied).resolve()
    else:
        binary = directory / "logos-aisim-lane"
        subprocess.run(
            [
                "docker",
                "build",
                "--output",
                f"type=local,dest={directory}",
                str(Path(__file__).resolve().parents[3] / "benchmarks" / "aisim"),
            ],
            check=True,
        )
    if not binary.is_file() or not os.access(binary, os.X_OK):
        raise ValueError(f"AISim lane binary is missing or not executable: {binary}")
    return binary


def run(args: argparse.Namespace) -> int:
    with tempfile.TemporaryDirectory(prefix="logos-aisim-lane-") as directory:
        binary = _lane_binary(Path(directory))
        previous = os.environ.get("E2E_AISIM_LANE_BINARY")
        os.environ["E2E_AISIM_LANE_BINARY"] = str(binary)
        try:
            return _run(args, binary)
        finally:
            if previous is None:
                del os.environ["E2E_AISIM_LANE_BINARY"]
            else:
                os.environ["E2E_AISIM_LANE_BINARY"] = previous


def _run(args: argparse.Namespace, binary: Path) -> int:
    profile = load_timing_profile(args.timing_profile)
    configure(project=args.project, speed=args.time_factor, local_images=args.local_images)
    args.out.parent.mkdir(parents=True, exist_ok=True)
    fixture = json.loads((Path(__file__).parents[1] / "fixtures" / "benchmark_profiles_public.json").read_text())
    for models in fixture["nodes"].values():
        for model, values in models.items():
            timing = profile["models"][model]
            values["cold_load_time_s"] = timing["cold_start_s"] / args.time_factor
            values["wake_from_sleep_time_s"] = timing["wake_s"] / args.time_factor
    seeded = args.out.parent / "timing-calibration.json"
    seeded.write_text(json.dumps(fixture))
    os.environ["E2E_PROFILE_FIXTURE"] = str(seeded.resolve())
    payload = {
        "schema_version": 1,
        "synthetic": True,
        "source_sha": git_head_sha(),
        "engine": {
            "name": "aisim-core",
            "version": AISIM_VERSION,
            "binary_sha256": hashlib.sha256(binary.read_bytes()).hexdigest(),
        },
        "time_factor": args.time_factor,
        "timing_profile": profile["profile_id"],
        "timing_profile_sha256": hashlib.sha256(args.timing_profile.read_bytes()).hexdigest(),
        "rate_per_simulated_s": args.rate,
        "provenance": profile["provenance"],
        "limitations": (
            "Planner cycle, tenure, idle sleep and failure backoff are scaled. "
            "Worker status polling and HTTP/process overhead remain wall time. "
            "Compare factor sensitivity before interpreting differences."
        ),
        "cases": [],
    }
    if args.paper_workload is not None:
        payload["paper_workload"] = {
            "profile_sha256": args.paper_profile_sha256,
            "requests_per_pattern": PAPER_REQUESTS,
            "deadline_simulated_s": args.timeout_s * args.time_factor,
            "scope": PAPER_SCOPE,
        }
    payload["source_dirty"] = bool(
        subprocess.check_output(["git", "status", "--porcelain"], cwd=Path(__file__).parents[3])
    )
    payload["source_diff_sha256"] = hashlib.sha256(
        subprocess.check_output(["git", "diff", "HEAD"], cwd=Path(__file__).parents[3])
    ).hexdigest()
    os.environ["E2E_PERF_TIMING_PROFILE_HOST"] = str(args.timing_profile.resolve())
    policies = args.policy or list(POLICIES)
    patterns = args.pattern or list(BENCHMARK_TRAFFIC_PATTERNS)
    seeds = args.seed or [int(payload["source_sha"][:12], 16)]
    if run_id := os.environ.get("GITHUB_RUN_ID"):
        payload["workflow_run_id"] = run_id
    payload["expected_cases"] = [
        [policy, pattern, seed] for policy in policies for pattern in patterns for seed in seeds
    ]
    try:
        for seed in seeds:
            for pattern in patterns:
                schedule, digests = _case_schedule(args, pattern, seed, profile)
                for policy in policies:
                    print(
                        f"CASE {policy}/{pattern}/seed={seed} n={len(schedule)} factor={args.time_factor}", flush=True
                    )
                    os.environ["E2E_RESIDENCY_POLICY"] = policy
                    compose.down(benchmark_topology=True)
                    compose._compose(
                        "up", "-d", "--no-build", "--wait", "--wait-timeout", "180", benchmark_topology=True
                    )
                    compose.wait_for_orchestrator(timeout_s=180)
                    bootstrap(fixture=seeded)
                    with AdminClient(compose.orchestrator_url(), compose.ADMIN_KEY) as admin:
                        state = admin.scheduler_state()
                        # The selected policy is exposed inside the capacity-planner state.
                        actual = state.get("residency_policy")
                        if actual != policy:
                            raise RuntimeError(f"policy mismatch: expected {policy}, observed {actual}")
                    started = time.monotonic()
                    results = asyncio.run(
                        run_requests(
                            schedule, url=compose.orchestrator_url(), speed=args.time_factor, timeout_s=args.timeout_s
                        )
                    )
                    events = []
                    for node in compose.BENCHMARK_NODE_SERVICES:
                        result = compose._compose(
                            "exec", "-T", node, "cat", "/app/state/events.jsonl", capture=True, check=False
                        )
                        events.extend({**json.loads(line), "node": node} for line in result.stdout.splitlines() if line)
                    logs = compose._compose("logs", "--no-color", "--tail", "2000", capture=True, check=False)
                    (args.out.parent / f"{policy}-{pattern}-{seed}.log").write_text(logs.stdout + logs.stderr)
                    summary = summarize(results, events)
                    case = {
                        "policy": policy,
                        "pattern": pattern,
                        "seed": seed,
                        **digests,
                        "wall_duration_s": time.monotonic() - started,
                        "summary": summary,
                        "requests": results,
                        "events": events,
                    }
                    payload["cases"].append(case)
                    write_outputs(args.out, payload)
                    print(json.dumps(summary), flush=True)
    finally:
        write_outputs(args.out, payload)
        compose.down(benchmark_topology=True)
    return int(payload["verdict"] != "PASS")


def _parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--policy", choices=POLICIES, action="append")
    parser.add_argument("--pattern", choices=BENCHMARK_TRAFFIC_PATTERNS, action="append")
    parser.add_argument("--seed", type=int, action="append")
    parser.add_argument("--requests-per-pattern", type=int, help="default 250, fixed at 1500 for paper schedules")
    parser.add_argument(
        "--paper-workload",
        type=Path,
        metavar="PATH",
        help="JSON with joint token pairs per model. Requires explicit --seed. " + PAPER_SCOPE,
    )
    parser.add_argument("--time-factor", type=float, default=10)
    parser.add_argument("--rate", type=float, default=0.3)
    parser.add_argument(
        "--timeout-s", type=float, help="Wall seconds per request (default 300, or 3600 / factor in paper mode)"
    )
    parser.add_argument("--timing-profile", type=Path, default=DEFAULT_PROFILE)
    parser.add_argument("--project", default="logos-e2e-perf-local")
    parser.add_argument("--local-images", action="store_true", help="reuse existing local simulation images")
    parser.add_argument("--out", type=Path, required=True)
    args = parser.parse_args(argv)
    if not math.isfinite(args.time_factor) or args.time_factor <= 0:
        parser.error("time factor must be finite and positive")
    if args.timeout_s is None:
        args.timeout_s = 3600 / args.time_factor if args.paper_workload else 300
    if not math.isfinite(args.timeout_s) or args.timeout_s <= 0:
        parser.error("timeout must be finite and positive")
    if args.paper_workload is not None:
        if not args.seed or len(set(args.seed)) != len(args.seed):
            parser.error("--paper-workload requires explicit, distinct --seed values")
        if args.requests_per_pattern not in (None, PAPER_REQUESTS):
            parser.error(f"--paper-workload requires {PAPER_REQUESTS} requests per pattern")
        args.requests_per_pattern = PAPER_REQUESTS
        if not math.isfinite(args.rate) or args.rate <= 0:
            parser.error("paper workload rate must be finite and positive")
        if any(served_context(model) != limit for model, limit in PAPER_CONTEXT.items()):
            parser.error("lane context limits differ from the paper")
        try:
            raw = args.paper_workload.read_bytes()
            args.paper_workload = json.loads(raw)
            validate_paper_profile(args.paper_workload)
            if "control_lengths" in args.paper_workload:
                for seed in args.seed:
                    for pattern in args.pattern or BENCHMARK_TRAFFIC_PATTERNS:
                        build_paper_schedule(pattern, seed, args.paper_workload, args.rate)
            args.paper_profile_sha256 = hashlib.sha256(raw).hexdigest()
        except (OSError, ValueError) as exc:
            parser.error(f"invalid paper workload: {exc}")
    elif args.requests_per_pattern is None:
        args.requests_per_pattern = 250
    return args


def main() -> int:
    return run(_parse_args())


if __name__ == "__main__":
    raise SystemExit(main())
