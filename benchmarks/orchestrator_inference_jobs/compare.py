"""Compare the orchestrator's async HTTP endpoints on the same simulated worker and database template."""

import argparse
import gzip
import json
import math
import statistics
import sys
import tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent / "gpu_worker" / "warm_inference"))
from measure import docker, run  # noqa: E402


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("network", "db-container", "worker-image", "orchestrator-image"):
        parser.add_argument("--" + name, required=True)
    parser.add_argument("--base", default="cfd5f149ea230b58c5611e14ed18e03e98bdb9b6")
    parser.add_argument("--native-orchestrator")
    parser.add_argument("--aisim", required=True, type=Path)
    parser.add_argument("--output", required=True, type=Path)
    parser.add_argument("--before", dest="reference_only", action="store_true")
    parser.add_argument("--smoke", action="store_true")
    parser.add_argument("--controller-cpus", default="12,13")
    parser.add_argument("--worker-cpus", default="6,7")
    parser.add_argument("--client-cpus", default="8,9")
    parser.add_argument("--clients", type=int, default=4)
    args = parser.parse_args()
    if not args.reference_only and not args.native_orchestrator:
        parser.error("paired run needs --native-orchestrator")
    args.batch_gateway = args.inventory = args.catalog = args.resource = args.cold = False
    args.reference_model = None
    with tempfile.TemporaryDirectory() as tmp:
        rounds = run(args, Path(tmp), workload=HERE / "jobs_client.py")
    metrics = []
    for row in rounds:
        m = {"jobs_s": row["jobs"] / row["elapsed_s"], "settled": row["settled_requests"]}
        for metric in ("submit_ms", "poll_ms", "total_ms"):
            v = sorted(s[metric] for s in row["samples"])
            for p in (50, 95, 99):
                m[f"{metric}_p{p}"] = v[math.ceil(len(v) * p / 100) - 1]
        metrics.append({"arm": row["arm"], **m})
    medians = {
        arm: {k: statistics.median(r[k] for r in metrics if r["arm"] == arm) for k in metrics[0] if k != "arm"}
        for arm in sorted({r["arm"] for r in metrics})
    }
    failures = []
    if len(medians) == 2:
        for k, v in medians["go"].items():
            before = medians["python"][k]
            if (k.endswith(("p95", "p99")) and v > before * 1.1 and v - before > 1) or (
                k == "jobs_s" and v < before * 0.9
            ):
                failures.append(k)
    output = args.output
    output.mkdir(parents=True, exist_ok=True)
    with gzip.open(output / "samples.json.gz", "wt") as f:
        json.dump(rounds, f)
    images = {"worker": args.worker_image, "python": args.orchestrator_image}
    if not args.reference_only:
        images["go"] = args.native_orchestrator
    report = {
        "baseline": args.base,
        "runs": metrics,
        "median": medians,
        "regressions": failures,
        "images": {k: docker("image", "inspect", "-f", "{{.Id}}", img) for k, img in images.items()},
        "cpu_sets": {k: getattr(args, k + "_cpus") for k in ("controller", "worker", "client")},
        "concurrency": args.clients,
    }
    (output / "results.json").write_text(json.dumps(report, indent=2) + "\n")
    print(json.dumps(medians))
    if failures:
        raise SystemExit("Regressions: " + ", ".join(failures))


if __name__ == "__main__":
    main()
