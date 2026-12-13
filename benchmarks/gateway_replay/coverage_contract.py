"""Exercise the instrumented Go process through the public HTTP and ledger contracts."""

import argparse
import json
import os
import subprocess
import threading
import time
import urllib.error
import urllib.request
from contextlib import contextmanager
from http.server import ThreadingHTTPServer
from pathlib import Path

import contract
import native_contract

PORT = 28082
PROVIDER_PORT = 29100


def sql(dsn, query):
    return subprocess.check_output(["psql", "-XqAt", "-v", "ON_ERROR_STOP=1", dsn, "-c", query], text=True).strip()


@contextmanager
def gateway(binary, coverage_dir, dsn, orchestrator_port):
    env = {
        **os.environ,
        "GOCOVERDIR": str(coverage_dir),
        "GO_GATEWAY_POSTGRES_DSN": dsn,
        "GO_GATEWAY_LISTEN": f"127.0.0.1:{PORT}",
        "LOGOS_ORCHESTRATOR_URL": f"http://127.0.0.1:{orchestrator_port}",
        "LOGOS_INTERNAL_SECRET": "evaluation-only",
    }
    with subprocess.Popen([str(binary)], env=env) as process:
        try:
            deadline = time.monotonic() + 20
            while process.poll() is None and time.monotonic() < deadline:
                try:
                    with urllib.request.urlopen(f"http://127.0.0.1:{PORT}/health", timeout=1):
                        break
                except (TimeoutError, urllib.error.URLError):
                    time.sleep(0.1)
            else:
                raise RuntimeError(f"gateway failed readiness, exit code {process.poll()}")
            yield
        finally:
            if process.poll() is None:
                process.terminate()
                try:
                    process.wait(15)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait()
            if process.returncode:
                raise RuntimeError(f"gateway exited with {process.returncode}")


def ledger(dsn, mark, expected):
    for _ in range(50):
        rows = json.loads(sql(dsn, contract.LEDGER_QUERY % mark))
        if len(rows) == expected and all(r["finalized"] for r in rows):
            return rows
        time.sleep(0.1)
    raise AssertionError(f"expected {expected} finalized rows, observed {len(rows)}")


def run(binary, coverage_dir, dsn):
    ready = sql(
        dsn,
        "SELECT current_database()='logos_gateway_contract_test' AND EXISTS "
        "(SELECT 1 FROM api_keys WHERE id=653 AND key_value='lg-contract-granted')",
    )
    if ready != "t":
        raise ValueError("expected a disposable logos_gateway_contract_test database with the contract fixture")
    coverage_dir.mkdir(parents=True, exist_ok=True)
    with ThreadingHTTPServer(("127.0.0.1", PROVIDER_PORT), contract.Provider) as server:
        provider = threading.Thread(target=server.serve_forever)
        provider.start()
        try:
            with gateway(binary, coverage_dir, dsn, PROVIDER_PORT):
                mark = int(sql(dsn, "SELECT coalesce(max(id),0) FROM log_entry"))
                responses = contract.probe(PORT, False)
                expected = sum(case.ledger is not None for case in contract.shared_cases(False))
                contract.verify_ledger(ledger(dsn, mark, expected), responses, False)
                native_contract.handoff()
            with gateway(binary, coverage_dir, dsn, native_contract.OFFLINE_PORT):
                mark = int(sql(dsn, "SELECT coalesce(max(id),0) FROM log_entry"))
                offline = native_contract.probe()
                native_contract.ledger(ledger(dsn, mark, len(offline)))
        finally:
            server.shutdown()
            provider.join()
    print(f"Verified {len(responses)} shared HTTP cases, {len(offline)} offline cloud cases and their ledgers")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, required=True)
    parser.add_argument("--coverdir", type=Path, required=True)
    args = parser.parse_args()
    run(args.binary.resolve(), args.coverdir.resolve(), os.environ["LOGOS_GATEWAY_CONTRACT_DSN"])
