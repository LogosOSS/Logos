"""Run native Messages and Responses through the controller, WebSocket worker and private lane."""

import argparse
import gzip
import hashlib
import json
import shutil
import statistics
import subprocess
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
        for k, candidate in medians["candidate"].items():
            reference = medians["reference"][k]
            if (k.endswith(("p95_ms", "p99_ms")) and candidate > max(reference * 1.1, reference + 1)) or (
                k.endswith("_rps") and candidate < reference * 0.9
            ):
                failures.append(k)
    return metrics, medians, failures


def main(workload=None, summarize_rounds=summarize):
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("network", "db-container", "worker-image", "orchestrator-image"):
        parser.add_argument("--" + name, required=True)
    parser.add_argument("--base", default="origin/main")
    parser.add_argument("--native-orchestrator")
    parser.add_argument("--client-image", help="Python replay client image with httpx and psycopg2")
    parser.add_argument("--reference-worker", type=Path, help="Go worker binary for a native reference release")
    parser.add_argument("--candidate", type=Path)
    parser.add_argument("--aisim", type=Path, required=True)
    parser.add_argument("--output", required=True, type=Path)
    parser.add_argument("--before", dest="reference_only", action="store_true")
    parser.add_argument("--smoke", action="store_true")
    parser.add_argument("--coverage-dir", type=Path, help="collect counters from instrumented smoke runs")
    parser.add_argument("--node", action="store_true", help="check the native node administration contracts")
    parser.add_argument("--media", action="store_true", help="exercise public audio and its usage ledger")
    parser.add_argument("--decision", action="store_true", help="exercise the calibrated SystemOne decision profile")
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

    def revision(ref):
        return subprocess.check_output(["git", "-C", HERE, "rev-parse", ref], text=True).strip()

    if args.node:
        if not args.smoke or args.reference_only:
            parser.error("node checks require a native-only smoke run")
        workload = HERE / "node_client.py"
    args.base = revision(args.base + "^{commit}")
    if args.reference_worker:
        paths = ("logos-orchestrator/go", "logos-workernode/control")
    else:
        paths = ("logos-orchestrator/src", "logos-workernode/logos_worker_node")
    source_trees = {source: revision(args.base + ":" + source) for source in paths}
    images = {}
    for arg, label in (
        ("worker_image", "worker_fixture"),
        ("client_image", "replay_client"),
        ("orchestrator_image", "reference_controller"),
        ("native_orchestrator", "candidate_controller"),
    ):
        tag = getattr(args, arg)
        if tag and (arg != "native_orchestrator" or not args.reference_only):
            images[label] = docker("image", "inspect", "-f", "{{.Id}}", tag)
            setattr(args, arg, images[label])
    binaries = {}
    with tempfile.TemporaryDirectory() as tmp:
        scratch = Path(tmp)
        artifacts = ["aisim"]
        if args.reference_worker:
            artifacts.append("reference_worker")
        if not args.reference_only:
            artifacts.append("candidate")
        for arg in artifacts:
            snapshot = scratch / arg
            shutil.copy2(getattr(args, arg), snapshot)
            setattr(args, arg, snapshot)
            binaries[arg] = hashlib.sha256(snapshot.read_bytes()).hexdigest()
        args.arm_output = args.output / "arms"
        args.arm_output.mkdir(parents=True, exist_ok=True)
        rounds = run(
            args,
            scratch,
            workload=workload
            or HERE
            / (
                "media_client.py"
                if args.media
                else (
                    "decision_client.py"
                    if args.decision
                    else "structured_client.py" if args.structured else "native_client.py"
                )
            ),
            native_protocols=True,
        )
        fixtures = {
            path.relative_to(scratch / "harness").as_posix(): hashlib.sha256(path.read_bytes()).hexdigest()
            for path in sorted((scratch / "harness").rglob("*.py"))
        }
    expected = 1 if args.reference_only or args.smoke else 6
    if len(rounds) != expected:
        raise SystemExit(f"Only {len(rounds)}/{expected} arms completed. See arm receipts and the workload log.")
    metrics, medians, failures = summarize_rounds(rounds)
    non_comparable = {}
    if workload and workload.name == "lifecycle_client.py":
        sequences = {tuple(job["kind"] for job in row["measurements"]) for row in rounds}
        if len(sequences) > 1:
            # Keep all regression checks active even when the totals cover different work.
            non_comparable["journal_to_restored"] = "Nightly rounds executed different job sequences."
    if args.media:
        if any(row["arm"] == "reference" and row["speech_contract"]["exact_replies"] != 65 for row in rounds):
            non_comparable["speech"] = "The released reference returned different bytes or content type."
            # Only compare speed when both implementations deliver the requested audio.
            failures = [key for key in failures if not key.startswith("speech_")]
        for row in rounds:
            if row["arm"] == "candidate" and row["speech_contract"]["exact_replies"] != 65:
                failures.append("speech response byte or content-type mismatch")
    if args.structured and any(r["arm"] == "candidate" and r["unstreamed_probe"]["http"] != 200 for r in rounds):
        failures.append("unstreamed job did not return its score")
    args.output.mkdir(parents=True, exist_ok=True)
    with gzip.open(args.output / "samples.json.gz", "wt") as f:
        json.dump(rounds, f)
    report = {
        "base": args.base,
        "candidate": revision("HEAD") if not args.reference_only else None,
        "rounds": metrics,
        "median": medians,
        "settled": sum(r["settled_requests"] for r in rounds),
        "regressions": failures,
        "non_comparable": non_comparable,
        "images": images,
        "reference_source_trees": source_trees,
        "reference_worker_sha256": binaries.get("reference_worker"),
        "go_worker_sha256": binaries.get("candidate"),
        "aisim_sha256": binaries["aisim"],
        "lane_fixture_sha256": fixtures,
        "cpu_sets": {k: getattr(args, k + "_cpus") for k in ("controller", "worker", "client")},
        "concurrency": args.clients,
    }
    (args.output / "results.json").write_text(json.dumps(report, indent=2) + "\n")
    print(json.dumps(medians))
    if failures:
        raise SystemExit("Regressions: " + ", ".join(failures))


if __name__ == "__main__":
    main()
