"""Record restart-time optimizer and completion outputs using the original service's measured run fixtures."""

import argparse
import copy
import gzip
import json
import sys
import types
from pathlib import Path


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--reference", type=Path, required=True)
    parser.add_argument("--testdata", type=Path, required=True)
    args = parser.parse_args()
    root = types.ModuleType("logos")
    root.__path__ = [str(args.reference / "src/logos")]
    sys.modules["logos"] = root
    from logos.benchmarks import completion, optimization

    with gzip.open(args.testdata / "selection.json.gz", "rt") as source:
        cases = json.load(source)
    runs = [r for r in cases[3]["runs"] if r["id"] in (10, 11, 12)]
    for run in runs:
        n = run["configuration"]["nightly"]
        n["parameters"] = {} if run["id"] == 10 else {"max_num_seqs": run["id"]}
        n["original"] = {} if run["id"] == 10 else {"max_num_seqs": 4}
    inputs = []
    baseline = {"kind": "baseline", "status": "success", "configuration": 1, "benchmark_id": 10, "parameters": {}}
    trials = [
        {"kind": "trial", "status": "success", "baseline_id": 10, "benchmark_id": i, "parameters": {"max_num_seqs": i}}
        for i in (11, 12)
    ]
    failed = {"kind": "trial", "status": "failed", "baseline_id": 10, "parameters": {"max_num_seqs": 2}}
    for report in (
        [baseline, *trials],
        trials,
        [failed],
        [baseline, failed],
        trials + [{"status": "adopted", "benchmark_id": 11}],
    ):
        search = {
            "state": {"selection_policy": optimization.SELECTION_POLICY},
            "attempted": [{}],
            "adaptive_baseline": {"max_num_seqs": 4},
            "reference_id": None,
        }
        ids = {r["benchmark_id"] for r in report if r.get("benchmark_id")}
        base = optimization.round_baseline_id(report)
        selected = [r for r in runs if r["id"] in ids | {base}]
        inputs.append(
            {
                "runs": selected,
                "report": report,
                "search": search,
                "optimizer": optimization.select_state(copy.deepcopy(search), selected, report),
                "result": completion.result(selected, report),
            }
        )
    (args.testdata / "rounds.json").write_text(json.dumps(inputs, separators=(",", ":")) + "\n")


if __name__ == "__main__":
    main()
