"""Compare complete confirmed and already-delivered repository replies in alternating worker containers."""

import argparse
import gzip
import hashlib
import json
import pathlib
import statistics
import subprocess

from compare_workspace import percentile

HERE = pathlib.Path(__file__).resolve().parent


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--candidate", required=True, type=pathlib.Path)
    parser.add_argument("--image", default="logos-worker-python:reference")
    parser.add_argument("--cpus", default="12,13")
    parser.add_argument("--output", type=pathlib.Path, default=HERE / "results")
    args = parser.parse_args()
    args.output.mkdir(parents=True, exist_ok=True)
    records, runs = [], []
    for idx, label in enumerate(("python", "go", "go", "python", "python", "go"), 1):
        command = "/candidate" if label == "go" else "python3 -m app.worker"
        docker = [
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
            "/bench/followup_replay.py",
            "--command",
            command,
            "--label",
            label,
            "--count",
            "20",
        ]
        rows = [json.loads(line) for line in subprocess.check_output(docker, text=True).splitlines()]
        batch = next(r for r in rows if r["phase"] == "batch")
        assert batch["comments"] == 10 and batch["sessions"] == 20
        stats = {k: batch[k] for k in ("sessions_s", "cpu_s", "peak_rss_kib")}
        for phase in ("reconciled", "delivered"):
            wall = [r["wall_ms"] for r in rows if r["phase"] == phase]
            assert len(wall) == 10
            for pct in (50, 95, 99):
                stats[f"{phase}_p{pct}_ms"] = percentile(wall, pct / 100)
        records.extend(dict(row, run=idx) for row in rows)
        runs.append({"run": idx, "implementation": label, "metrics": stats})
        print(f"Finished {idx}/6 ({label})", flush=True)
    median = {
        label: {
            key: statistics.median(r["metrics"][key] for r in runs if r["implementation"] == label)
            for key in runs[0]["metrics"]
        }
        for label in ("python", "go")
    }
    baseline, candidate = median["python"], median["go"]
    failures = [
        k
        for k in baseline
        if ("p95" in k or "p99" in k) and candidate[k] - baseline[k] > 1 and candidate[k] > baseline[k] * 1.10
    ]
    if candidate["sessions_s"] < 0.90 * baseline["sessions_s"]:
        failures.append("sessions_s")
    with gzip.open(args.output / "followup-samples.jsonl.gz", "wt") as stream:
        for row in records:
            stream.write(json.dumps(row) + "\n")
    report = {
        "baseline": "cfd5f149ea230b58c5611e14ed18e03e98bdb9b6",
        "runtime_image": subprocess.check_output(
            ["docker", "image", "inspect", "--format", "{{.Id}}", args.image], text=True
        ).strip(),
        "candidate_sha256": hashlib.sha256(args.candidate.read_bytes()).hexdigest(),
        "cpuset": args.cpus,
        "runs": runs,
        "median": median,
        "failures": failures,
    }
    (args.output / "followup-comparison.json").write_text(json.dumps(report, indent=2) + "\n")
    print(json.dumps(median, indent=2))
    if failures:
        raise SystemExit("Regressions: " + ", ".join(failures))


if __name__ == "__main__":
    main()
