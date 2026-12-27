"""Merge atomic Go profiles from unit, subprocess and protocol tests for Sonar."""

import argparse
from pathlib import Path

MODULE = "logos.local/gateway/"
DIRECTORY = "logos-gateway/"


def merge(profiles, destination, module=MODULE, directory=DIRECTORY):
    blocks = {}
    for profile in profiles:
        lines = profile.read_text().splitlines()
        if not lines or lines[0] != "mode: atomic":
            raise ValueError(f"{profile}: expected an atomic Go coverage profile")
        total = 0
        for line in lines[1:]:
            span, statements, hits = line.split()
            if not span.startswith(module):
                raise ValueError(f"{profile}: unexpected module in {span}")
            span = directory + span[len(module) :]
            count, hits = int(statements), int(hits)
            previous_count, previous_hits = blocks.get(span, (count, 0))
            if count != previous_count:
                raise ValueError(f"{profile}: source differs at {span}")
            blocks[span] = count, previous_hits + hits
            total += hits
        if not total:
            raise ValueError(f"{profile}: tests recorded no execution")
    destination.parent.mkdir(parents=True, exist_ok=True)
    with destination.open("w") as output:
        output.write("mode: atomic\n")
        for span, (statements, hits) in sorted(blocks.items()):
            output.write(f"{span} {statements} {hits}\n")


if __name__ == "__main__":
    args = argparse.ArgumentParser(description=__doc__)
    args.add_argument("--module", default=MODULE)
    args.add_argument("--directory", default=DIRECTORY)
    args.add_argument("--out", type=Path, required=True)
    args.add_argument("profiles", type=Path, nargs="+")
    inputs = args.parse_args()
    merge(inputs.profiles, inputs.out, inputs.module.rstrip("/") + "/", inputs.directory.rstrip("/") + "/")
