"""Combine complete historical worker packages with one common replay driver."""

import argparse
import io
import json
import subprocess
import tarfile
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
WORKER = ROOT / "logos-orchestrator/go/worker"
DRIVER = "38021168de40bd7c302025e58fa3f926f01263a2"
FIXTURES = ("paper_replay_test.go", "replay_engine_test.go", "replay_switch_test.go")
BUILDS = {
    "base": "78cb38ef16ff8511774a9512931a911b0d41dc5a",
    "first": "dac42eed5586885ae372f642abc564bb2b43f30a",
    "final": "2035a47a7fd26716c6c076d9439ffe88b95fec75",
    "before": "09e88968effa773608897e8752ae3cb62836c55a",
    "after": "f577a8defb99386b3dbb0aa65e6e7976fb95291a",
}


def package(revision):
    data = subprocess.check_output(
        ["git", "archive", "--format=tar", f"{revision}:{WORKER.relative_to(ROOT)}"], cwd=ROOT
    )
    with tarfile.open(fileobj=io.BytesIO(data)) as archive:
        return {
            f.name: archive.extractfile(f).read()
            for f in archive
            if f.isfile() and f.name == Path(f.name).name and f.name.endswith(".go")
        }


def write_overlay(out, name, fixtures):
    dest = out / (name + "-worker")
    dest.mkdir(exist_ok=True)
    # Start by hiding all current files. A new protocol or test helper may
    # depend on types that do not exist in any of the reference revisions.
    changes = {str(f.resolve()): "" for f in WORKER.glob("*.go")}
    for filename, code in (package(BUILDS[name]) | fixtures).items():
        target = dest / filename
        target.write_bytes(code)
        changes[str((WORKER / filename).resolve())] = str(target.resolve())
    (out / (name + ".json")).write_text(json.dumps({"Replace": changes}))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("out", type=Path)
    parser.add_argument("builds", nargs="+", choices=BUILDS)
    args = parser.parse_args()
    args.out.mkdir(parents=True, exist_ok=True)
    driver = package(DRIVER)
    for name in args.builds:
        write_overlay(args.out, name, {key: driver[key] for key in FIXTURES})


if __name__ == "__main__":
    main()
