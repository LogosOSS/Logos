"""Read cumulative CPU and resident memory for the worker process in its PID namespace."""

import json
import os
from pathlib import Path


def main():
    process = Path("/proc/1")
    stat = (process / "stat").read_text().rsplit(")", 1)[1].split()
    memory = dict(row.split(":", 1) for row in (process / "status").read_text().splitlines() if ":" in row)
    print(
        json.dumps(
            {
                "cpu_seconds_pid1": (int(stat[11]) + int(stat[12])) / os.sysconf("SC_CLK_TCK"),
                "rss_kib_pid1": int(memory["VmRSS"].split()[0]),
                "peak_rss_kib_pid1": int(memory["VmHWM"].split()[0]),
            }
        )
    )


if __name__ == "__main__":
    main()
