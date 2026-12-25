"""Time the actual Core and worker Docker checks inside a Linux runner image."""

import argparse
import json
import math
import os
import statistics
import subprocess
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path


class Fixture(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200 if self.path == "/health" else 404)
        self.end_headers()
        self.wfile.write(b'{"status":"ok","database":true}')

    def log_message(self, *_):
        pass


def measure(command, heartbeat, samples):
    rows = []
    for iteration in range(3 + samples):
        heartbeat.touch()
        start = time.perf_counter()
        with subprocess.Popen(command, stdout=subprocess.DEVNULL) as child:
            _, status, usage = os.wait4(child.pid, 0)
            child.returncode = os.waitstatus_to_exitcode(status)
            if child.returncode != 0:
                raise subprocess.CalledProcessError(child.returncode, command)
        if iteration >= 3:
            rows.append(
                (
                    (time.perf_counter() - start) * 1000,
                    (usage.ru_utime + usage.ru_stime) * 1000,
                    usage.ru_maxrss / 1024,
                )
            )
    return {
        key: {"median": round(statistics.median(col), 2), "p95": round(sorted(col)[math.ceil(samples * 0.95) - 1], 2)}
        for key, col in zip(("wall_ms", "cpu_ms", "peak_rss_mib"), zip(*rows), strict=True)
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--go-binary", help="Path to the compiled agent-health probe")
    parser.add_argument("--samples", type=int, default=21)
    args = parser.parse_args()
    if args.samples < 1:
        parser.error("--samples must be positive")
    heartbeat = Path("/run/logos-agent-worker/heartbeat")
    heartbeat.parent.mkdir(parents=True, exist_ok=True)
    commands = {
        "worker": [sys.executable, "-m", "app.worker", "--healthcheck"],
        "core": [
            sys.executable,
            "-c",
            "import urllib.request,sys;"
            "sys.exit(0 if urllib.request.urlopen('http://127.0.0.1:8082/health',timeout=4).status==200 else 1)",
        ],
    }
    if args.go_binary:
        commands = {name: [args.go_binary, name] for name in commands}
    with ThreadingHTTPServer(("127.0.0.1", 8082), Fixture) as server:
        thread = threading.Thread(target=server.serve_forever)
        thread.start()
        try:
            for name, command in commands.items():
                print(json.dumps({name: measure(command, heartbeat, args.samples)}), flush=True)
        finally:
            server.shutdown()
            thread.join()


if __name__ == "__main__":
    main()
