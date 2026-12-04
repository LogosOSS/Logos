"""Run native Messages and Responses through the controller, WebSocket worker and private lane."""

import argparse
import gzip
import hashlib
import json
import statistics
import sys
import tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent / "gpu_worker" / "warm_inference"))
from measure import docker, quantile, run  # noqa: E402


def summarize(rounds):
    metrics = []
    for row in rounds:
        result = {"arm": row["arm"]}
        for name, samples in row["samples_ns"].items():
            for index, measure in ((0, "first_content"), (1, "completion")):
                if index == 0 and not name.endswith("_sse"):
                    continue
                for p in (50, 95, 99):
                    result[f"{name}_{measure}_p{p}_ms"] = quantile([s[index] for s in samples], p / 100)
            result[f"{name}_rps"] = len(samples) * 1e9 / row["elapsed_ns"][name]
        metrics.append(result)
    medians = {
        arm: {k: statistics.median(r[k] for r in metrics if r["arm"] == arm) for k in metrics[0] if k != "arm"}
        for arm in sorted({r["arm"] for r in metrics})
    }
    failures = []
    if len(medians) == 2:
        for k, go in medians["go"].items():
            py = medians["python"][k]
            if (k.endswith(("p95_ms", "p99_ms")) and go > max(py * 1.1, py + 1)) or (
                k.endswith("_rps") and go < py * 0.9
            ):
                failures.append(k)
    return metrics, medians, failures


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("network", "db-container", "worker-image", "orchestrator-image"):
        parser.add_argument("--" + name, required=True)
    parser.add_argument("--base", default="cfd5f149ea230b58c5611e14ed18e03e98bdb9b6")
    parser.add_argument("--native-orchestrator")
    parser.add_argument("--candidate", type=Path)
    parser.add_argument("--aisim", type=Path, required=True)
    parser.add_argument("--output", required=True, type=Path)
    parser.add_argument("--before", dest="reference_only", action="store_true")
    parser.add_argument("--smoke", action="store_true")
    parser.add_argument(
        "--structured", action="store_true", help="exercise reranking, embedding and native vLLM operations"
    )
    parser.add_argument("--controller-cpus", default="12,13")
    parser.add_argument("--worker-cpus", default="6,7")
    parser.add_argument("--client-cpus", default="8,9")
    parser.add_argument("--clients", type=int, default=4)
    args = parser.parse_args()
    if not args.reference_only and not (args.native_orchestrator and args.candidate):
        parser.error("paired run needs --native-orchestrator and --candidate (native GPU worker)")
    args.batch_gateway = args.inventory = args.catalog = args.resource = args.cold = False
    args.reference_model = None
    with tempfile.TemporaryDirectory() as tmp:
        rounds = run(
            args,
            Path(tmp),
            workload=HERE / ("structured_client.py" if args.structured else "native_client.py"),
            native_protocols=True,
        )
    metrics, medians, failures = summarize(rounds)
    args.output.mkdir(parents=True, exist_ok=True)
    with gzip.open(args.output / "samples.json.gz", "wt") as f:
        json.dump(rounds, f)
    images = {"worker_fixture": args.worker_image, "python_controller": args.orchestrator_image}
    if not args.reference_only:
        images["go_controller"] = args.native_orchestrator
    report = {
        "base": args.base,
        "rounds": metrics,
        "median": medians,
        "settled": sum(r["settled_requests"] for r in rounds),
        "regressions": failures,
        "images": {k: docker("image", "inspect", "-f", "{{.Id}}", img) for k, img in images.items()},
        "go_worker_sha256": (
            hashlib.sha256(args.candidate.read_bytes()).hexdigest() if not args.reference_only else None
        ),
        "cpu_sets": {k: getattr(args, k + "_cpus") for k in ("controller", "worker", "client")},
        "concurrency": args.clients,
    }
    (args.output / "results.json").write_text(json.dumps(report, indent=2) + "\n")
    print(json.dumps(medians))
    if failures:
        raise SystemExit("Regressions: " + ", ".join(failures))


if __name__ == "__main__":
    main()
