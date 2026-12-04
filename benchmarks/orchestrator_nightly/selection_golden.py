"""Record complete selection summaries from the original service's own historic and current policy tests."""

import argparse
import gzip
import json
import sys
import types
from pathlib import Path

import pytest


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--reference", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    root = types.ModuleType("logos")
    root.__path__ = [str(args.reference / "src/logos")]
    sys.modules["logos"] = root
    from logos.benchmarks import nightly_store

    cases = []
    original = nightly_store._summarize

    def capture(runs, workload, detail):
        result = original(runs, workload, detail)
        cases.append(json.loads(json.dumps(dict(runs=runs, workload=workload, detail=detail, expected=result))))
        return result

    nightly_store._summarize = capture
    tests = args.reference / "tests/unit/benchmarks/test_nightly_selection_summary.py"
    if (
        pytest.main(["--rootdir", str(args.reference), "--noconftest", "-p", "no:cacheprovider", "-q", str(tests)])
        or not cases
    ):
        raise SystemExit("Failed to generate original comparisons")
    args.output.write_bytes(
        gzip.compress(json.dumps(cases, separators=(",", ":"), ensure_ascii=False).encode(), mtime=0)
    )


if __name__ == "__main__":
    main()
