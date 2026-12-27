"""Compare FlashInfer helper wall time in two worker source trees using one local GPU runtime."""

from __future__ import annotations

import argparse
import json
import os
import re
import signal
import statistics
import subprocess
import sys
import tempfile
import time
from pathlib import Path

DEFAULT_MODELS = ("Qwen/Qwen2.5-Coder-7B-Instruct-AWQ", "Qwen/Qwen2.5-Coder-14B-Instruct-AWQ")
HELPER = "logos_worker_node.flashinfer_warmup"
COMPLETION = re.compile(
    r"FlashInfer warmup completed in [\d.]+s \(single_prefill=(\d+)/(\d+), batch_prefill=(\d+)/(\d+),"
)
HIT = "FlashInfer warmup cache hit; verified persistent kernels"
RUNTIME_ENV = (
    "PATH",
    "LD_LIBRARY_PATH",
    "VIRTUAL_ENV",
    "CC",
    "CXX",
    "CUDA_HOME",
    "CUDA_PATH",
    "CUDA_DEVICE_ORDER",
    "CUDA_VISIBLE_DEVICES",
    "NVIDIA_VISIBLE_DEVICES",
    "NVIDIA_DRIVER_CAPABILITIES",
    "TORCH_CUDA_ARCH_LIST",
    "MAX_JOBS",
)


def run_helper(source: Path, cache: Path, models: list[str], timeout: int, arm: str, expect_hit: bool) -> float:
    env = {key: os.environ[key] for key in RUNTIME_ENV if key in os.environ}
    env.update(HOME=str(cache), FLASHINFER_WORKSPACE_BASE=str(cache), HF_HUB_OFFLINE="1")
    command = [sys.executable, "-E", "-B", "-m", HELPER, "--workspace-base", str(cache)]
    for model in models:
        command.extend(("--model", model))
    start = time.perf_counter()
    with subprocess.Popen(
        command, cwd=source, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, start_new_session=True
    ) as process:
        try:
            output, _ = process.communicate(timeout=timeout)
        except subprocess.TimeoutExpired as exc:
            os.killpg(process.pid, signal.SIGKILL)
            process.communicate()
            raise ValueError(f"{arm} helper exceeded {timeout} seconds") from exc
    elapsed = time.perf_counter() - start
    if process.returncode:
        raise ValueError(f"{arm} helper exited with status {process.returncode}")
    log = output.decode(errors="replace")
    summary = COMPLETION.search(log)
    hit = HIT in log
    if expect_hit:
        if hit and summary is None:
            return elapsed
        raise ValueError(f"{arm} helper did not report the expected verified cache hit")
    if hit or summary is None:
        raise ValueError(f"{arm} helper did not report a full warmup")
    single, single_total, batch, batch_total = map(int, summary.groups())
    if single != single_total or batch != batch_total or min(single, batch) == 0:
        raise ValueError(f"{arm} warmup incomplete (single {single}/{single_total}, batch {batch}/{batch_total})")
    return elapsed


def compare(baseline: Path, candidate: Path, models: list[str], pairs: int, timeout: int) -> dict:
    if min(pairs, timeout) < 1:
        raise ValueError("Pairs and timeout must be positive integers")
    sources = {"baseline": baseline.resolve(), "candidate": candidate.resolve()}
    helper_file = Path("logos_worker_node", "flashinfer_warmup.py")
    for arm, source in sources.items():
        if not (source / helper_file).is_file() or not (source / "logos_worker_node" / "__init__.py").is_file():
            raise ValueError(f"{arm} must contain the Python worker package and warmup helper")
    if (baseline / helper_file).samefile(candidate / helper_file):
        raise ValueError("Baseline and candidate must refer to separate helper files")
    with tempfile.TemporaryDirectory(prefix="logos-flashinfer-") as workspace:
        cache = Path(workspace).resolve()
        setup = {arm: run_helper(source, cache, models, timeout, arm, False) for arm, source in sources.items()}
        artifacts = cache / ".cache" / "flashinfer"
        if not any(artifacts.glob(".logos-warmup-*.json")):
            raise ValueError("Candidate setup did not produce a warmup receipt in the private cache")
        runs = []
        for pair in range(pairs):
            order = ("candidate", "baseline") if pair % 2 else ("baseline", "candidate")
            for arm in order:
                seconds = run_helper(sources[arm], cache, models, timeout, arm, arm == "candidate")
                runs.append({"arm": arm, "seconds": seconds})
    # The upgrade path inherits main's kernels. It cannot represent a fresh installation.
    with tempfile.TemporaryDirectory(prefix="logos-flashinfer-fresh-") as workspace:
        fresh = Path(workspace)
        cold_after = run_helper(sources["candidate"], fresh, models, timeout, "candidate cold", False)
        first_hit = run_helper(sources["candidate"], fresh, models, timeout, "candidate repeat", True)
    medians = {arm: statistics.median(r["seconds"] for r in runs if r["arm"] == arm) for arm in sources}
    return {
        "metric": "flashinfer_helper_wall_seconds",
        "models": models,
        "empty_cache_seconds": {"baseline": setup["baseline"], "candidate": cold_after},
        "upgrade_seconds": setup["candidate"],
        "repeat_after_install_seconds": first_hit,
        "warm_cache_runs": runs,
        "median_seconds": medians,
        "median_seconds_saved": medians["baseline"] - medians["candidate"],
    }


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--baseline", type=Path, required=True, help="Baseline directory containing logos_worker_node")
    parser.add_argument(
        "--candidate", type=Path, required=True, help="Candidate directory containing logos_worker_node"
    )
    parser.add_argument("--model", action="append", help="Model shape selector for both helpers (repeatable)")
    parser.add_argument("--pairs", type=int, default=3, help="Number of timed baseline/candidate pairs")
    parser.add_argument("--timeout", type=int, default=300, help="Timeout in seconds for each helper subprocess")
    args = parser.parse_args()
    try:
        result = compare(args.baseline, args.candidate, args.model or list(DEFAULT_MODELS), args.pairs, args.timeout)
    except (OSError, ValueError) as exc:
        parser.exit(1, f"FlashInfer comparison failed: {exc}\n")
    print(json.dumps(result, indent=2))


if __name__ == "__main__":
    main()
