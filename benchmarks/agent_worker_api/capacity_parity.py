"""Compare both runtimes on the observations exercised by the Agent's existing capacity tests.

Run with the logos-agent development virtualenv. Requires Go on PATH.
"""

import argparse
import dataclasses
import datetime
import json
import math
import os
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

import pytest

AGENT = Path(__file__).resolve().parents[2] / "logos-agent"
sys.path.insert(0, str(AGENT))


def wire(value):
    """JSON transports have no non-finite numbers. Unusable telemetry travels as null."""
    if isinstance(value, dict):
        return {key: wire(item) for key, item in value.items()}
    if isinstance(value, list):
        return [wire(item) for item in value]
    if isinstance(value, float) and not math.isfinite(value):
        return None
    return value


def main():
    from app import capacity

    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--write-reference", type=Path, help="write the Python samples for a separate Go test invocation"
    )
    args = parser.parse_args()
    original = capacity.parse_scheduler_state
    with tempfile.NamedTemporaryFile(mode="w", encoding="utf-8", suffix=".jsonl") as stream:

        def record(payload, lane=None, ours=None, own_api_key_id=None, *, discount_own=True):
            now = datetime.datetime.now(datetime.timezone.utc)
            result = original(payload, lane, ours, own_api_key_id, discount_own=discount_own)
            settings = capacity.settings
            case = dict(
                payload=wire(payload),
                lane=sorted(lane) if lane is not None else None,
                ours=ours,
                key="" if own_api_key_id is None else str(own_api_key_id),
                discount=discount_own,
                now=now.isoformat(),
                age=settings.capacity_stale_after_s,
                result=dataclasses.asdict(result),
                start=capacity.start_decision(result, running=1, paused=0, max_parallel=2),
                pause=capacity.pause_decision(result),
                resume=capacity.resume_decision(result),
                startBelow=settings.start_below_load,
                pauseAbove=settings.pause_above_load,
            )
            stream.write(json.dumps(case, allow_nan=False) + "\n")
            return result

        capacity.parse_scheduler_state = record
        try:
            status = pytest.main(
                ["-q", str(AGENT / "tests/test_capacity.py"), str(AGENT / "tests/test_dynamic_capacity.py")]
            )
        finally:
            capacity.parse_scheduler_state = original
        if status:
            return status
        stream.flush()
        if args.write_reference:
            shutil.copyfile(stream.name, args.write_reference)
            return 0
        env = dict(os.environ, LOGOS_AGENT_CAPACITY_REFERENCE=stream.name)
        return subprocess.run(
            ["go", "test", "-mod=readonly", "-count=1", "-v", "-run", "^TestPythonReference$", "./capacity"],
            cwd=AGENT / "go",
            env=env,
        ).returncode


if __name__ == "__main__":
    sys.exit(main())
