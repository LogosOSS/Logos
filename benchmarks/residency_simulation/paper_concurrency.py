"""Compare observed engine concurrency with full-context KV capacity in the v3 paper runs.

The unit is one lane sample with running work, so long decodes contribute many
observations. The waiting gauge covers the engine's queue only. The export omits
num_parallel, so we derive the full-context hint from the same engine's readback.
"""

from __future__ import annotations

import argparse
import csv
import hashlib
import json
import math
from collections import Counter
from pathlib import Path


def _key(row):
    return row["node"], row["model"], row["pid"]


def _cell(folder: Path, cell: Path, checksums: dict) -> Counter:
    for name in ("run_meta.json", "engine_launches.csv", "lane_timeline.csv"):
        path = cell / name
        with path.open("rb") as source:
            if hashlib.file_digest(source, "sha256").hexdigest() != checksums[str(path.relative_to(folder))]:
                raise ValueError(f"Checksum mismatch for {name}")
    end = float(json.loads((cell / "run_meta.json").read_text())["total_wall_time_s"])
    if not 0 < end < math.inf:
        raise ValueError("Invalid measurement duration")
    launches = {}
    with (cell / "engine_launches.csv").open(newline="", encoding="utf-8") as source:
        for row in csv.DictReader(source):
            if _key(row) in launches or row["capture_status"] != "complete" or row["readback_state"] != "captured":
                raise ValueError("Ambiguous or incomplete engine readback")
            launches[_key(row)] = row

    counts = Counter()
    with (cell / "lane_timeline.csv").open(newline="", encoding="utf-8") as source:
        for row in csv.DictReader(source):
            offset = float(row["t_offset_s"])
            if not 0 <= offset <= end:
                continue
            if not row["requests_running"] or not row["queue_waiting"]:
                counts["missing_gauges"] += 1
                continue
            running, waiting = float(row["requests_running"]), float(row["queue_waiting"])
            if not all(n.is_integer() and n >= 0 for n in (running, waiting)):
                raise ValueError("Invalid engine request gauge")
            if not running:
                continue
            launch = launches.get(_key(row))
            if (
                not launch
                or float(launch["t_offset_s"]) > offset
                or row["tp"] != launch["observed_tp"]
                or row["max_model_len"] != launch["observed_max_model_len"]
                or int(row["kv_cache_memory_bytes"].removesuffix("G")) * 2**30 != int(launch["kv_cache_memory_bytes"])
            ):
                raise ValueError("Active lane sample lacks a matching engine launch")
            capacity = int(launch["observed_kv_tokens"]) // int(launch["observed_max_model_len"])
            if capacity < 1:
                raise ValueError("KV cache cannot serve the full context")
            counts["running"] += 1
            # The first comparison uses only the two directly observed gauges.
            if running > 1:
                counts["multiple"] += 1
                counts["multiple_without_wait"] += waiting == 0
            if running > capacity:
                counts["above_capacity"] += 1
                counts["above_without_wait"] += waiting == 0
    if not counts["running"]:
        raise ValueError("No active samples in measurement window")
    return counts


def summarize(package: Path) -> dict:
    report = {}
    for policy, scenario in (("demand", "anontool-sleep"), ("simple", "anontool-sleep-simple")):
        pooled = Counter()
        cells = {}
        for seed in (42, 43, 44):
            folder = package / "results" / f"seed{seed}"
            checksums = json.loads((folder / "SHA256SUMS.json").read_text())
            for pattern in ("burst", "poisson", "sequential", "mixed"):
                counts = _cell(folder, folder / "cells" / scenario / pattern, checksums)
                cells[f"{seed}/{pattern}"] = counts
                pooled.update(counts)
        report[policy] = {"pooled": pooled, "cells": cells}
    return report


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--package", type=Path, required=True, help="Extracted v3 replication package root")
    print(json.dumps(summarize(parser.parse_args().package), indent=2))
