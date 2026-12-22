"""Compare the release answer-cache seed commands on an isolated, migrated contract database."""

import argparse
import json
import math
import os
import platform
import statistics
import subprocess
import tempfile
import time
import uuid
from pathlib import Path

import psycopg2

ROOT = Path(__file__).resolve().parents[2]


def main(args):
    base = subprocess.check_output(
        ["git", "-C", ROOT, "rev-parse", "--verify", "--end-of-options", args.base + "^{commit}"], text=True
    ).strip()
    examples = [
        {
            "question": "Where is café order {{number}} " + f"from shop {i}?",
            "intent": "delivery",
            "answer": "In transit.",
        }
        for i in range(24)
    ]
    dataset = "\n".join(json.dumps(entry) for entry in examples)
    runs, minimum_cosine = [], 1.0
    dsn = os.environ["LOGOS_ORCHESTRATOR_CONTRACT_DSN"]
    env = {**os.environ, "LOGOS_DB_URL": dsn, "HF_HUB_OFFLINE": "1", "OMP_NUM_THREADS": "2", "MKL_NUM_THREADS": "2"}
    with tempfile.TemporaryDirectory() as temp, psycopg2.connect(dsn) as db, db.cursor() as cur:
        cur.execute("SELECT current_database()")
        if cur.fetchone()[0] != "logos_orchestrator_contract_test":
            raise ValueError("use a disposable, migrated orchestrator contract database with team 501")
        archive = subprocess.check_output(["git", "-C", ROOT, "archive", base, "logos-orchestrator/src"])
        subprocess.run(["tar", "-xf", "-", "-C", temp], input=archive, check=True)
        env["PYTHONPATH"] = str(Path(temp) / "logos-orchestrator/src")
        reference = [args.python, "-m", "logos.answer_reuse.seed"]
        candidate = [args.binary, "seed-answers"]
        baseline = None
        for arm in ("python", "go", "go", "python", "python", "go"):
            name = "seed-replay-" + uuid.uuid4().hex
            scope = "team:501:" + name
            command = (reference if arm == "python" else candidate) + ["--team-id", "501", "--context", name]
            try:
                start = time.monotonic_ns()
                proc = subprocess.run(command, env=env, input=dataset, capture_output=True, text=True)
                elapsed = time.monotonic_ns() - start
                if proc.returncode or f"{scope}: stored 24, already present 0" not in proc.stdout:
                    raise RuntimeError(f"seed {arm} failed: {proc.stdout[-250:]} {proc.stderr[-750:]}")
                cur.execute(
                    "SELECT question_normalized,intent,answer_template,source,embedding FROM answer_cache "
                    "WHERE context_id=%s ORDER BY question_normalized",
                    (scope,),
                )
                rows = cur.fetchall()
                if len(rows) != len(examples):
                    raise ValueError("incomplete seed import")
                if baseline is None:
                    baseline = rows
                for expected, actual in zip(baseline, rows):
                    if expected[:4] != actual[:4] or len(actual[4]) != 384:
                        raise ValueError("seed content or vector dimensions differ")
                    a, b = expected[4], actual[4]
                    cosine = sum(x * y for x, y in zip(a, b)) / (math.hypot(*a) * math.hypot(*b))
                    if cosine < 0.999:
                        raise ValueError(f"incompatible embeddings: cosine={cosine}")
                    minimum_cosine = min(cosine, minimum_cosine)
                runs.append({"arm": arm, "elapsed_ns": elapsed, "stored": len(rows)})
            finally:
                db.rollback()
                cur.execute("DELETE FROM answer_cache WHERE context_id=%s", (scope,))
                db.commit()
    medians = {
        arm: statistics.median(r["elapsed_ns"] for r in runs if r["arm"] == arm) / 1e6 for arm in ("python", "go")
    }
    report = {
        "reference": base,
        "os": platform.system(),
        "arch": platform.machine(),
        "metric": "process start to exit, including FP32 model load and import",
        "cpu_threads": 2,
        "runs": runs,
        "median_ms": medians,
        "minimum_embedding_cosine": minimum_cosine,
    }
    args.output.write_text(json.dumps(report, indent=2) + "\n")
    if medians["go"] > max(medians["python"] * 1.1, medians["python"] + 1):
        raise SystemExit("seed import exceeded latency gate")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base", default="origin/main", help="fetched PR base revision")
    parser.add_argument("--python", type=Path, required=True, help="locked reference Python interpreter")
    parser.add_argument("--binary", type=Path, required=True, help="Go release executable")
    parser.add_argument("--output", type=Path, required=True)
    main(parser.parse_args())
