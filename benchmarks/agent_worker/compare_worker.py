"""Measure the dedicated worker's outbound control connection and idle scheduler."""

import argparse
import gzip
import hashlib
import json
import pathlib
import statistics
import subprocess

from compare_workspace import percentile

HERE = pathlib.Path(__file__).resolve().parent


def run(args, implementation):
    command = "/candidate" if implementation == "go" else "python3 -m app.worker"
    cmd = [
        "docker",
        "run",
        "--rm",
        "--network",
        "none",
        "--read-only",
        "--cap-drop=ALL",
        "--security-opt",
        "no-new-privileges",
        "--cpuset-cpus",
        args.cpus,
        "--cpus",
        "2",
        "--memory",
        "512m",
        "--tmpfs",
        "/tmp:mode=1777",
        "--tmpfs",
        "/run/logos-agent-worker:mode=1777",
        "-v",
        f"{HERE}:/bench:ro",
        "-v",
        f"{args.candidate.resolve()}:/candidate:ro",
        "--entrypoint",
        "python3",
        args.image,
        "/bench/worker_replay.py",
        "--command",
        command,
        "--label",
        implementation,
        "--batches",
        str(args.batches),
    ]
    return [json.loads(line) for line in subprocess.check_output(cmd, text=True).splitlines()]


def summarize(rows, batches):
    meta = next(r for r in rows if r["phase"] == "lifecycle")
    calls = meta["peer_calls"]
    for op in (
        "heartbeat",
        "volumes/pending",
        "store/sessions_in_status",
        "store/get_controls",
        "store/agent_key_id",
        "store/has_waiting_remote_sessions",
        "capacity/snapshot",
        "store/sessions_awaiting_checks",
        "store/sessions_owing_a_reply",
        "store/disposable_workspaces",
        "store/sessions_owing_a_replacement",
        "replies",
    ):
        if not calls.get(op):
            raise ValueError(f"Worker did not exercise {op}")
    stats = {k: meta[k] for k in ("ready_ms", "register_ms", "shutdown_ms", "cpu_s", "VmHWM_kib", "VmRSS_kib")}
    wall = []
    for batch in range(batches):
        values = [r for r in rows if r.get("batch") == batch]
        assert len(values) == 8
        wall.append(max(r["wall_ms"] for r in values))
    stats["batch_replies_s"] = 8000 / statistics.mean(wall)
    for phase in ("messages", "screenshot"):
        values = [r["wall_ms"] for r in rows if r["phase"] == phase]
        assert len(values) == 4 * batches
        for quantile in (50, 95, 99):
            stats[f"{phase}_p{quantile}_ms"] = percentile(values, quantile / 100)
    return stats


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", default="logos-worker-python:reference")
    parser.add_argument("--candidate", required=True, type=pathlib.Path)
    parser.add_argument("--batches", type=int, default=5)
    parser.add_argument("--cpus", default="12,13")
    parser.add_argument("--output", type=pathlib.Path, default=HERE / "results")
    args = parser.parse_args()
    args.output.mkdir(parents=True, exist_ok=True)
    records, summaries = [], []
    partial = args.output / "worker-incomplete.jsonl"
    with partial.open("w") as stream:
        for idx, impl in enumerate(("python", "go", "go", "python", "python", "go"), 1):
            rows = run(args, impl)
            block = [dict(row, run=idx) for row in rows]
            for row in block:
                stream.write(json.dumps(row) + "\n")
            stream.flush()
            records.extend(block)
            summaries.append(dict(summarize(rows, args.batches), run=idx, implementation=impl))
            print(f"Finished {idx}/6 ({impl})", flush=True)
    by_language = {
        language: {
            k: statistics.median(r[k] for r in summaries if r["implementation"] == language)
            for k in summaries[0]
            if k not in ("run", "implementation")
        }
        for language in ("python", "go")
    }
    failures = []
    for key, original in by_language["python"].items():
        candidate = by_language["go"][key]
        if key.endswith("_ms") and "p50" not in key and candidate - original > 1 and candidate > 1.10 * original:
            failures.append(key)
        if key == "batch_replies_s" and candidate < 0.90 * original:
            failures.append(key)
    with gzip.open(args.output / "worker-samples.jsonl.gz", "wt") as dest:
        for record in records:
            dest.write(json.dumps(record) + "\n")
    image_id = subprocess.check_output(["docker", "image", "inspect", "--format", "{{.Id}}", args.image], text=True)
    report = {
        "reference_commit": "cfd5f149ea230b58c5611e14ed18e03e98bdb9b6",
        "runtime_image": image_id.strip(),
        "candidate_sha256": hashlib.sha256(args.candidate.read_bytes()).hexdigest(),
        "cpuset": args.cpus,
        "batches_per_run": args.batches,
        "runs": summaries,
        "median": by_language,
        "failures": failures,
    }
    (args.output / "worker-comparison.json").write_text(json.dumps(report, indent=2) + "\n")
    partial.unlink()
    print(json.dumps(by_language, indent=2))
    if failures:
        raise SystemExit("Regressions: " + ", ".join(failures))


if __name__ == "__main__":
    main()
