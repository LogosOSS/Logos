"""Measure validation, ordered prompts and calibrated readout in the two service implementations."""

import argparse
import gzip
import json
import math
import platform
import statistics
import subprocess
import tarfile
import tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[1]
GOLDEN = REPO / "logos-orchestrator/go/systemone/testdata/reference.json"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--python", type=Path, required=True, help="interpreter with the Python service's dependencies")
    parser.add_argument("--base", default="cfd5f149ea230b58c5611e14ed18e03e98bdb9b6")
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--samples", type=int, default=300)
    args = parser.parse_args()
    args.output.mkdir(parents=True, exist_ok=True)
    arms = ["python", "go", "go", "python", "python", "go"]
    summary = []
    with tempfile.TemporaryDirectory() as tmp:
        scratch = Path(tmp)
        source = scratch / "logos-orchestrator/src"
        with tempfile.TemporaryFile() as archive:
            subprocess.run(
                ["git", "-C", REPO, "archive", args.base, "logos-orchestrator/src"], stdout=archive, check=True
            )
            archive.seek(0)
            with tarfile.open(fileobj=archive) as tar:
                tar.extractall(tmp, filter="data")
        binary = scratch / "probe"
        subprocess.run(["go", "build", "-o", binary, HERE / "probe.go"], cwd=REPO / "logos-orchestrator/go", check=True)
        for i, arm in enumerate(arms):
            output = args.output / f"{i+1}-{arm}.json.gz"
            cmd = (
                [args.python, HERE / "reference.py", "--source", source]
                if arm == "python"
                else [binary, "--golden", GOLDEN]
            )
            subprocess.run([*cmd, "--samples", str(args.samples), "--output", output], check=True)
            with gzip.open(output, "rt") as f:
                samples = sorted(json.load(f)["samples_ns"])
            summary.append(
                {
                    "arm": arm,
                    **{f"p{q}_us": samples[math.ceil(q * len(samples) / 100) - 1] / 1000 for q in (50, 95, 99)},
                }
            )
    medians = {
        arm: {k: statistics.median(r[k] for r in summary if r["arm"] == arm) for k in ("p50_us", "p95_us", "p99_us")}
        for arm in set(arms)
    }
    failures = [
        k for k in ("p95_us", "p99_us") if medians["go"][k] > max(1.1 * medians["python"][k], medians["python"][k] + 10)
    ]
    report = {
        "baseline": args.base,
        "platform": platform.platform(),
        "rounds": summary,
        "median": medians,
        "regressions": failures,
    }
    (args.output / "results.json").write_text(json.dumps(report, indent=2) + "\n")
    print(json.dumps(medians))
    if failures:
        raise SystemExit("Regressions: " + ", ".join(failures))


if __name__ == "__main__":
    main()
