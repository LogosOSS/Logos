"""Read cumulative CPU and resident memory for the worker process in its PID namespace."""

import json
import os
import sys
import urllib.request
from pathlib import Path


def main(port=80):
    process = Path("/proc/1")
    stat = (process / "stat").read_text().rsplit(")", 1)[1].split()
    memory = dict(row.split(":", 1) for row in (process / "status").read_text().splitlines() if ":" in row)
    # The public status API is served by the same PID 1 that owns the bridge.
    with urllib.request.urlopen(f"http://127.0.0.1:{port}/", timeout=5) as response:
        if json.load(response)["service"] != "LogosWorkerNode":
            raise ValueError("unexpected worker service")
    with urllib.request.urlopen(f"http://127.0.0.1:{port}/openapi.json", timeout=5) as response:
        if json.load(response)["info"]["title"] != "LogosWorkerNode":
            raise ValueError("unexpected OpenAPI schema")
    print(
        json.dumps(
            {
                "executable_pid1": os.readlink(process / "exe"),
                "cpu_seconds_pid1": (int(stat[11]) + int(stat[12])) / os.sysconf("SC_CLK_TCK"),
                "rss_kib_pid1": int(memory["VmRSS"].split()[0]),
                "peak_rss_kib_pid1": int(memory["VmHWM"].split()[0]),
            }
        )
    )


if __name__ == "__main__":
    main(int(sys.argv[1]) if len(sys.argv) > 1 else 80)
