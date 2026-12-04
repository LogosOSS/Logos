"""Report native Core route/RPC coverage from the running FastAPI definitions and Go handler."""

import argparse
import json
import os
import subprocess
import sys
import tempfile
from pathlib import Path


def main():
    agent = Path(__file__).resolve().parents[2] / "logos-agent"
    sys.path.insert(0, str(agent))
    from app import worker_rpc
    from app.main import app

    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--write-reference", type=Path, help="write the FastAPI contract for a Go test container")
    args = parser.parse_args()
    published = json.loads((agent / "go/api_docs/openapi.json").read_text())
    if app.openapi() != published:
        raise RuntimeError("The served Go OpenAPI document differs from the Python API contract")
    routes = {
        path: [
            method.upper()
            for method in operations
            if method in {"get", "head", "post", "put", "patch", "delete", "options"}
        ]
        for path, operations in app.openapi()["paths"].items()
    }
    contract = {"routes": routes, "rpc": sorted(worker_rpc.handlers)}
    if args.write_reference:
        args.write_reference.write_text(json.dumps(contract))
        return 0
    with tempfile.NamedTemporaryFile(mode="w", encoding="utf-8", suffix=".json") as stream:
        json.dump(contract, stream)
        stream.flush()
        env = dict(os.environ, LOGOS_AGENT_ROUTING_CONTRACT=stream.name)
        return subprocess.run(
            ["go", "test", "-mod=readonly", "-count=1", "-v", "-run", "^TestMigrationRoutes$", "."],
            cwd=agent / "go",
            env=env,
        ).returncode


if __name__ == "__main__":
    sys.exit(main())
