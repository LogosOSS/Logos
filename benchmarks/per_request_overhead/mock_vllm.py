#!/usr/bin/env python3
"""The native worker launches the same HTTP engine used by the direct measurements."""

import os
import sys
from pathlib import Path

if __name__ == "__main__":
    if "--version" in sys.argv:
        os.execv("/app/harness/gpusim/bin/vllm", ["vllm", "--version"])
    if sys.argv[1:2] != ["serve"] or "--port" not in sys.argv:
        raise SystemExit("Expected vllm serve MODEL --port PORT")
    port = sys.argv[sys.argv.index("--port") + 1]
    os.execv(
        sys.executable,
        [
            sys.executable,
            "-m",
            "uvicorn",
            "mock_lane:app",
            "--app-dir",
            str(Path(__file__).parent),
            "--host",
            "127.0.0.1",
            "--port",
            port,
            "--no-access-log",
            "--log-level",
            "warning",
        ],
    )
