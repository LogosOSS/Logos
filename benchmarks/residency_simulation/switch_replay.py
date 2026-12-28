"""Prepare paired unload/reload workloads for the Go registry replay."""

from __future__ import annotations

import argparse
import json
import math
import random
from pathlib import Path

from .current_replay import PATTERNS, POLICIES, _inputs
from .service_sensitivity import calibrate_lru, sample_service


def _profile(loaded, load, unload, prefill, decode):
    return {
        "tensor_parallel_size": 1,
        "context": 4096,
        "kv_tokens": 4096,
        "max_sequences": 1,
        "kv_budget_mb": 512,
        "loaded_vram_mb": loaded,
        "sleeping_residual_mb": 0,
        "wake_from_sleep_time_s": 0,
        "cold_load_time_s": load,
        "unload_time_s": unload,
        "serial_prefill": True,
        "prefill_tokens_s": prefill,
        "decode_s": [decode] * 4,
    }


def _trace(seed, pattern, first):
    # Generate the offered work up front. No request waits for the previous
    # one to complete, even on the low-rate, regularly spaced schedule.
    rng = random.Random(f"switch-{seed}-{pattern}")
    rows = []
    now = 0.0
    second = "B" if first == "A" else "A"
    for i in range(120):
        primary, alternate = (first, second) if (i // 6) % 2 == 0 else (second, first)
        if pattern == "burst":
            # Start a long stream. During its decode queue work for its peer.
            slot = i % 6
            now = 110 * (i // 6) + (0, 0.7, 0.85, 1, 3, 5)[slot]
            model = primary if slot == 0 else alternate
        elif pattern == "poisson":
            if i:
                now += rng.expovariate(1 / 15)
            model = rng.choice((first, second))
        elif pattern == "sequential":
            now = 45 * i
            model = primary
        elif pattern == "mixed":
            if i:
                now += rng.uniform(0.2, 1.5) if i % 4 else rng.uniform(20, 90)
            model = primary if rng.random() < 0.8 else alternate
        else:
            raise ValueError(f"Unknown pattern {pattern}")
        prompt = rng.choice((116, 308, 436, 768, 1536, 3072))
        output = rng.choice((32, 48, 64, 96, 128, 256))
        if pattern == "burst" and slot == 0:
            output = rng.choice((320, 512, 768))
        rows.append(
            dict(index=i, model=model, prompt_tokens=prompt, output_tokens=output, arrival_s=now, context_limit=False)
        )
    return rows


def _small(seed, load, unload):
    # Only the first service profile uses a measured reload time. The
    # second models a larger process. Their footprints cannot coexist.
    first = ("A", "B")[seed % 2]
    return {
        "seed": seed,
        "no_sleep": True,
        "gpus_per_worker": 1,
        "gpu_memory_mb": 12124,
        "models": {
            "A": _profile(5120, load, unload, 850, 0.05),
            "B": _profile(8192, 1.5 * load, 1.5 * unload, 550, 0.075),
        },
        "initial": [[{"model": first, "devices": "0", "awake": True}]],
        "patterns": [_trace(seed, name, first) for name in PATTERNS],
    }


def _without_sleep(data, unload):
    return {
        **data,
        "no_sleep": True,
        "initial": [[lane for lane in worker if lane["awake"]] for worker in data["initial"]],
        "models": {
            name: {**p, "unload_time_s": unload, "sleeping_residual_mb": 0, "wake_from_sleep_time_s": 0}
            for name, p in data["models"].items()
        },
    }


def _thin_wide(data):
    # Keep one quarter of two-device arrivals at their original timestamps.
    # Sampling uses request positions only and is identical across policies.
    rng = random.Random(f"wide-{data['seed']}")
    patterns = []
    for jobs in data["patterns"]:
        wide = [i for i, job in enumerate(jobs) if data["models"][job["model"]]["tensor_parallel_size"] == 2]
        dropped = set(rng.sample(wide, len(wide) - len(wide) // 4))
        patterns.append([job for i, job in enumerate(jobs) if i not in dropped])
    return {**data, "patterns": patterns}


def prepare(seeds, package, load, unload, rare=False, standby=False, lru_service=False):
    if package:
        calibration = calibrate_lru(package / "results") if lru_service else None
        for data in _inputs(package / "results", "observed", "simple", seeds=seeds):
            if rare:
                data = _thin_wide(data)
            if calibration is not None:
                sample_service(data, calibration)
            yield data if standby else _without_sleep(data, unload)
    else:
        for seed in seeds:
            sample = _small(seed, load, unload)
            for policy in POLICIES:
                yield {**sample, "policy": policy}


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    source = parser.add_mutually_exclusive_group(required=True)
    source.add_argument("--package", type=Path, help="Resample the paper workload using its measured cold load times")
    source.add_argument("--load", type=float, help="Small two-model workload, seconds to load the first model")
    release = parser.add_mutually_exclusive_group(required=True)
    release.add_argument("--unload", type=float, help="Seconds to unload a model or the smaller of the two")
    release.add_argument(
        "--standby", action="store_true", help="Keep the paper's original sleep and wake service model"
    )
    parser.add_argument("--rare", action="store_true", help="Retain only a quarter of two-device requests")
    parser.add_argument("--lru-service", action="store_true", help="Sample first-token times from Sleep-LRU seed 42")
    parser.add_argument("--seed", type=int, action="append", required=True)
    parser.add_argument("--out", type=Path, required=True)
    args = parser.parse_args(argv)
    if not args.package and (args.rare or args.standby or args.lru_service):
        parser.error("--rare, --standby and --lru-service require --package")
    if len(set(args.seed)) != len(args.seed) or any(
        not 0 < t < math.inf for t in (args.load, args.unload) if t is not None
    ):
        parser.error("Provide unique seeds and positive finite durations")
    args.out.mkdir(parents=True, exist_ok=True)
    for data in prepare(args.seed, args.package, args.load, args.unload, args.rare, args.standby, args.lru_service):
        path = args.out / f"{data['seed']}-{data['policy']}.in.json"
        path.write_text(json.dumps(data, allow_nan=False) + "\n")


if __name__ == "__main__":
    main()
