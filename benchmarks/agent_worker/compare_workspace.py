"""Run three interleaved pairs and apply the gateway replay's latency and throughput limits."""

import argparse
import gzip
import hashlib
import json
import math
import pathlib
import statistics
import subprocess

HERE = pathlib.Path(__file__).resolve().parent
PHASES = ("ssh-trust", "prepare", "agent", "snapshot", "finalize")


def percentile(values, fraction):
    return sorted(values)[math.ceil(len(values) * fraction) - 1]


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--reference", required=True, type=pathlib.Path, help="Original workspace source directory")
    parser.add_argument("--candidate", required=True, type=pathlib.Path, help="Native Linux workspace executable")
    parser.add_argument("--cpus", default="12,13")
    parser.add_argument("--rounds", type=int, default=35)
    parser.add_argument("--image", default="mcr.microsoft.com/playwright:v1.65.0-noble")
    parser.add_argument("--output", type=pathlib.Path, default=HERE / "results")
    args = parser.parse_args()
    args.output.mkdir(parents=True, exist_ok=True)
    records = []
    summaries = []
    for run, impl in enumerate(("python", "go", "go", "python", "python", "go"), 1):
        command = "python3 /reference/run_session.py" if impl == "python" else "/usr/local/bin/logos-agent-workspace"
        cmd = [
            "docker",
            "run",
            "--rm",
            "--network",
            "none",
            "--add-host",
            "api.github.com:127.0.0.1",
            "--read-only",
            "--cap-drop=ALL",
            "--security-opt",
            "no-new-privileges",
            "--user",
            "10001:10001",
            "--cpuset-cpus",
            args.cpus,
            "--cpus",
            "2",
            "--memory",
            "512m",
            "--tmpfs",
            "/tmp:exec,mode=1777",
            "--tmpfs",
            "/opt/logos-workspace-tools/node_modules/.bin:exec,mode=1777",
            "--tmpfs",
            "/workspace:mode=1777",
            "--tmpfs",
            "/logos:mode=1777",
            "-v",
            f"{HERE}:/bench:ro",
            "-v",
            f"{args.reference.resolve()}:/reference:ro",
            "-v",
            f"{args.candidate.resolve()}:/usr/local/bin/logos-agent-workspace:ro",
            "--entrypoint",
            "python3",
            args.image,
            "/bench/workspace_replay.py",
            "--command",
            command,
            "--rounds",
            str(args.rounds),
            "--label",
            impl,
        ]
        rows = [json.loads(line) for line in subprocess.check_output(cmd, text=True).splitlines()]
        assert len(rows) == len(PHASES) * args.rounds
        for row in rows:
            row["run"] = run
        records.extend(rows)
        for phase in PHASES:
            group = [r for r in rows if r["phase"] == phase]
            wall = [r["wall_ms"] for r in group]
            stats = {k: percentile(wall, v) for k, v in (("p50_ms", 0.5), ("p95_ms", 0.95), ("p99_ms", 0.99))}
            stats["serial_phases_s"] = 1000 / statistics.mean(wall)
            stats["cpu_ms"] = statistics.mean(r["cpu_ms"] for r in group)
            stats["process_hwm_kib"] = statistics.median(r["process_hwm_kib"] for r in group)
            summaries.append({"implementation": impl, "run": run, "phase": phase, **stats})
    comparisons = {}
    failures = []
    for phase in PHASES:
        ref, candidate = (
            {
                k: statistics.median(r[k] for r in summaries if r["phase"] == phase and r["implementation"] == impl)
                for k in ("p50_ms", "p95_ms", "p99_ms", "serial_phases_s", "cpu_ms", "process_hwm_kib")
            }
            for impl in ("python", "go")
        )
        comparisons[phase] = {"python": ref, "go": candidate}
        for metric in ("p95_ms", "p99_ms", "serial_phases_s"):
            ratio = candidate[metric] / ref[metric]
            if (metric == "serial_phases_s" and ratio < 0.90) or (
                metric != "serial_phases_s" and ratio > 1.10 and candidate[metric] - ref[metric] > 1
            ):
                failures.append(f"{phase} {metric}")
    with gzip.open(args.output / "workspace-samples.jsonl.gz", "wt") as dest:
        for record in records:
            dest.write(json.dumps(record) + "\n")
    image_id = subprocess.check_output(
        ["docker", "image", "inspect", "--format", "{{.Id}}", args.image], text=True
    ).strip()
    report = {
        "baseline": "cfd5f149ea230b58c5611e14ed18e03e98bdb9b6",
        "image": image_id,
        "workspace_binary_sha256": hashlib.sha256(args.candidate.read_bytes()).hexdigest(),
        "cpuset": args.cpus,
        "rounds_per_run": args.rounds,
        "runs": summaries,
        "median": comparisons,
        "failures": failures,
    }
    (args.output / "workspace-comparison.json").write_text(json.dumps(report, indent=2) + "\n")
    print(json.dumps(comparisons, indent=2))
    if failures:
        raise SystemExit("Regressions: " + ", ".join(failures))


if __name__ == "__main__":
    main()
