"""Generate candidate sequences from the original scheduler's own adaptive-plan tests."""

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
    from logos.benchmarks import adaptive_plan

    cases = []
    original = adaptive_plan.options

    def capture(current, incumbent, attempted, limits, extra_choices=None):
        value = original(current, incumbent, attempted, limits, extra_choices)
        cases.append(
            json.loads(
                json.dumps(
                    dict(
                        current=current,
                        incumbent=incumbent,
                        attempted=attempted,
                        limits=limits,
                        options=extra_choices,
                        expected=value,
                    )
                )
            )
        )
        return value

    adaptive_plan.options = capture
    path = args.reference / "tests/unit/benchmarks/test_adaptive_plan.py"
    if (
        pytest.main(["--rootdir", str(args.reference), "--noconftest", "-p", "no:cacheprovider", "-q", str(path)])
        or not cases
    ):
        raise SystemExit("Failed to generate original plans")
    args.output.write_bytes(
        gzip.compress(json.dumps(cases, separators=(",", ":"), ensure_ascii=False).encode(), mtime=0)
    )


if __name__ == "__main__":
    main()
