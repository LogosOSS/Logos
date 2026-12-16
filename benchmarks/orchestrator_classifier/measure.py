"""Replay the same six questions against fresh Python and Go encoder processes."""

import argparse
import base64
import hashlib
import json
import math
import statistics
import struct
import subprocess
import tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[1]
CORPUS = REPO / "logos-gateway/testdata/minilm.json"
SOURCE = "logos-orchestrator/src/logos/classification/laura_embedding_classifier.py"


def capture(*args):
    return subprocess.check_output(args, text=True)


def quantiles(values):
    data = sorted(values)
    return {f"p{q}": data[math.ceil(q / 100 * len(data)) - 1] / 1000 for q in (50, 95, 99)}


def run(args, work):
    (work / "laura_embedding_classifier.py").write_text(capture("git", "-C", REPO, "show", f"{args.base}:{SOURCE}"))
    questions = json.loads(CORPUS.read_text())
    reference = [struct.unpack("<384f", base64.b64decode(row["vector"])) for row in questions]
    corpus = CORPUS
    if args.long:
        # Exercise attention at a normal paragraph length and at BERT's
        # 256-token truncation limit. The first Python pass is the independent
        # reference for these generated inputs.
        sentence = "The model answers questions about product orders and tracks a delayed delivery. "
        questions = [{"text": (sentence * count).strip(), "nfd": (sentence * count).strip()} for count in (4, 24)]
        reference = [None] * len(questions)
        corpus = work / "paragraphs.json"
        corpus.write_text(json.dumps(questions))
    common = [
        "docker",
        "run",
        "--rm",
        "--network",
        "none",
        "--cpus",
        "2",
        "--cpuset-cpus",
        args.cores,
        "--memory",
        "2g",
        "-e",
        "OMP_NUM_THREADS=2",
        "-e",
        "OPENBLAS_NUM_THREADS=2",
        "-e",
        "MKL_NUM_THREADS=2",
        "-e",
        "MODEL_DIR=/model",
        "-e",
        "CORPUS=/corpus.json",
        "-v",
        f"{args.model.resolve()}:/model:ro",
        "-v",
        f"{corpus}:/corpus.json:ro",
    ]
    baseline = [
        "-e",
        "HF_HUB_OFFLINE=1",
        "-v",
        f"{HERE / 'encoder.py'}:/replay.py:ro",
        "-v",
        f"{work / 'laura_embedding_classifier.py'}:/app/src/logos/classification/laura_embedding_classifier.py:ro",
        "--entrypoint",
        "python",
        args.python_image,
        "/replay.py",
    ]
    runs = []
    for arm in ("python", "go", "go", "python", "python", "go"):
        rows = [
            json.loads(line)
            for line in capture(*common, *(baseline if arm == "python" else [args.go_image])).splitlines()
        ]
        expected = list(range(len(questions))) * 24
        if [row["Case"] for row in rows] != expected:
            raise ValueError(f"{arm}: incomplete or reordered replay")
        worst = 0.0
        for row in rows:
            vector = row["Vector"]
            if len(vector) != 384 or not all(math.isfinite(x) for x in vector):
                raise ValueError(f"{arm}: invalid embedding")
            if reference[row["Case"]] is None:
                if arm != "python":
                    raise ValueError("missing Python reference")
                reference[row["Case"]] = vector
            worst = max(worst, max(abs(x - y) for x, y in zip(vector, reference[row["Case"]], strict=True)))
        if worst > 1e-5:
            raise ValueError(f"{arm}: numerical error {worst}")
        timings = [row["Micros"] for row in rows]
        runs.append({"arm": arm, "ms": quantiles(timings), "max_coordinate_error": worst, "samples_us": timings})
    summary = {
        arm: {k: statistics.median(r["ms"][k] for r in runs if r["arm"] == arm) for k in ("p50", "p95", "p99")}
        for arm in ("python", "go")
    }
    with (args.model / "model.safetensors").open("rb") as model:
        model_sha = hashlib.file_digest(model, "sha256").hexdigest()
    regression = [
        k for k in ("p95", "p99") if summary["go"][k] > max(1.1 * summary["python"][k], summary["python"][k] + 1)
    ]
    return {
        "latency_regressions": regression,
        "base": capture("git", "-C", REPO, "rev-parse", args.base).strip(),
        "images": {
            arm: capture("docker", "image", "inspect", "-f", "{{.Id}}", ref).strip()
            for arm, ref in [("python", args.python_image), ("go", args.go_image)]
        },
        "model_sha256": model_sha,
        "cores": args.cores,
        "threads": 2,
        "corpus_sha256": hashlib.sha256(corpus.read_bytes()).hexdigest(),
        "median_ms": summary,
        "runs": runs,
    }


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base", required=True)
    parser.add_argument("--python-image", required=True)
    parser.add_argument("--go-image", required=True)
    parser.add_argument("--cores", default="0,1")
    parser.add_argument("--long", action="store_true", help="compare two paragraph lengths and token truncation")
    parser.add_argument("--model", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    with tempfile.TemporaryDirectory() as tmp:
        report = run(args, Path(tmp))
    args.output.write_text(json.dumps(report, indent=2) + "\n")
    print(json.dumps(report["median_ms"]))
    raise SystemExit(bool(report["latency_regressions"]))
