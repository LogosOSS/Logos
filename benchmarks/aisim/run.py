"""Compare vLLM sequence limits with the offline AISim engine."""

import argparse
import json
import math
import random
import subprocess
from importlib.metadata import version
from pathlib import Path

SCENARIO = Path(__file__).with_name("scenario.json")
WORKLOAD_MODEL = "Qwen/Qwen3.6-35B-A3B"


def write_trace(profile_path, output, block_size):
    """Resample the same marginal token lengths used by the Logos E2E workload."""
    profile = json.loads(profile_path.read_text())["models"][WORKLOAD_MODEL]
    rng = random.Random(42)
    records = []
    next_block = 0
    for index in range(32):
        prompt = rng.choice(profile["prompt_token_samples"])
        generation = rng.choice(profile["output_token_samples"])
        if type(prompt) is not int or prompt < 1 or type(generation) is not int or generation < 2:
            raise ValueError("The replay needs positive prompt lengths and at least two generated tokens per request")
        blocks = (prompt + block_size - 1) // block_size
        records.append(
            {
                "timestamp": index,
                "input_length": prompt,
                "output_length": generation,
                "hash_ids": list(range(next_block, next_block + blocks)),
            }
        )
        next_block += blocks
    output.write_text("".join(json.dumps(record) + "\n" for record in records))
    return records


def validate_prediction(report, scenario, records):
    """Require completed work, matching estimator data, and usable latency samples."""
    requests = len(records)
    expected = {
        "num_requests": requests,
        "completed_requests": requests,
        "num_ttft_samples": requests,
        "num_tpot_samples": requests,
        "total_input_tokens": sum(r["input_length"] for r in records),
        "total_output_tokens": sum(r["output_length"] for r in records),
    }
    for key, value in expected.items():
        if report.get(key) != value:
            raise ValueError(f"Expected {key}={value}, received {report.get(key)!r}")
    provenance = report["prediction_provenance"]["aggregated"]
    if provenance["data_version"] != scenario["engine"]["backend_version"] or provenance["estimator"] != "op_level":
        raise ValueError(f"Unexpected estimator or performance table: {provenance}")
    for key in ("duration_ms", "output_throughput_tok_s", "p95_ttft_ms", "p95_tpot_ms"):
        value = report.get(key)
        if type(value) not in (int, float) or not math.isfinite(value) or value <= 0:
            raise ValueError(f"Invalid {key}: {value!r}")
    expected_rate = expected["total_output_tokens"] / (report["duration_ms"] / 1000)
    if not math.isclose(report["output_throughput_tok_s"], expected_rate, rel_tol=1e-6):
        raise ValueError("Output throughput disagrees with completed tokens and modeled duration")


def run(output, profile):
    output.mkdir(parents=True, exist_ok=True)
    if any(output.iterdir()):
        raise ValueError(f"Choose an empty output directory: {output}")
    scenario = json.loads(SCENARIO.read_text())
    engine = scenario["engine"]
    scheduler = engine["workers"]["aggregated"]["scheduler"]
    sequence_limit = scheduler["max_sequences"]
    if sequence_limit < 2:
        raise ValueError("The reference lane must admit at least two sequences for comparison")
    traffic = scenario["traffic"]
    source = traffic["source"]
    records = write_trace(profile, output / source["paths"][0], source["block_size"])
    rows = [
        "## AISim engine predictions",
        "",
        f"AISim {version('aisim')} · {engine['model']} · {engine['hardware']} · {engine['backend']} "
        f"{engine['backend_version']} · tensor parallelism {engine['workers']['aggregated']['parallelism']['tensor']}",
        "",
        f"{len(records)} requests sampled from the Logos {WORKLOAD_MODEL} length distributions (seed 42), "
        f"offered concurrency {traffic['load']['concurrency']}. Timings are modeled for the reference engine.",
        "",
        "| vLLM max sequences | Completed | Predicted p95 TTFT (ms) | Predicted p95 TPOT (ms) | "
        "Predicted output tok/s |",
        "| ---: | ---: | ---: | ---: | ---: |",
    ]
    for limit in (sequence_limit, sequence_limit // 2):
        scheduler["max_sequences"] = limit
        case = f"seq-{limit}"
        config = output / f"{case}.json"
        config.write_text(json.dumps(scenario, indent=2) + "\n")
        result_dir = output / case
        subprocess.run(
            ["aisim", "predict", "--stack", "engine", "--config", config.name, "--output-dir", case],
            cwd=output,
            check=True,
        )
        report = json.loads((result_dir / "prediction.json").read_text())
        validate_prediction(report, scenario, records)
        rows.append(
            f"| {limit} | {report['completed_requests']} | {report['p95_ttft_ms']:.2f} | "
            f"{report['p95_tpot_ms']:.2f} | {report['output_throughput_tok_s']:.2f} |"
        )
    (output / "summary.md").write_text("\n".join(rows) + "\n")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path, help="empty directory for effective configs and prediction reports")
    parser.add_argument("profile", type=Path, help="Logos E2E timing profile supplying request lengths")
    args = parser.parse_args()
    run(args.output, args.profile)
