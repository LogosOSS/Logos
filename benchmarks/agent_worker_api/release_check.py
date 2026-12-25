"""Probe the Go Core with production capabilities and the old worker's on-disk owners."""

import argparse
import http.client
import json
import os
import subprocess
import sys
import time
import uuid
from pathlib import Path


def prepare():
    root = Path("/historical")
    shot = root / "609/screenshots/example.png"
    shot.parent.mkdir(parents=True, exist_ok=True)
    shot.write_bytes(b"archived screenshot fixture")
    for path in (root / "609", shot.parent, shot):
        os.chown(path, 10001, 10001)
        path.chmod(0o700 if path.is_dir() else 0o400)
    (shot.parent / "linked.png").symlink_to(shot.name)
    Path("/identity/agent_worker_keys").chmod(0o400)


def probe():
    from replay import HEADERS

    def request(method, path, headers=None, body=None):
        client = http.client.HTTPConnection("127.0.0.1", 8082, timeout=5)
        try:
            client.request(method, path, body=body, headers=headers or {})
            response = client.getresponse()
            return response.status, response.read()
        finally:
            client.close()

    for _ in range(60):
        try:
            code, data = request("GET", "/health")
            if code == 200 and json.loads(data)["database"]:
                break
        except (OSError, ValueError):
            pass
        time.sleep(0.25)
    else:
        raise RuntimeError("Core never became ready")
    code, data = request("GET", "/openapi.json")
    assert code == 200 and "/sessions" in json.loads(data)["paths"]
    for path in ("/docs", "/redoc", "/docs/oauth2-redirect"):
        code, data = request("GET", path)
        assert code == 200 and b"<html" in data.lower(), (path, code)
    assert request("GET", "/health/")[0] == 307
    bearer = {"Authorization": f"Bearer {Path('/identity/operator').read_text()}"}
    assert request("GET", "/sessions/609/screenshots/example.png")[0] == 401
    code, data = request("GET", "/sessions/609/screenshots/example.png", bearer)
    assert (code, data) == (200, b"archived screenshot fixture"), ("archived screenshot", code)
    assert request("GET", "/sessions/609/screenshots/linked.png", bearer)[0] == 404
    code, data = request("POST", "/worker/v1/store/egress_grant", HEADERS, b'{"session_id":1}')
    assert code == 200 and json.loads(data)["status"] == "running", ("root-owned worker key", code)
    code, data = request("GET", "/triggers", bearer)
    assert code == 200 and not json.loads(data)["polling"]
    print("Signed operator, protected historical artifact, symlink rejection and protected worker identity passed.")


def run():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--baseline", required=True)
    parser.add_argument("--candidate", required=True)
    parser.add_argument("--user", default="0:0")
    args = parser.parse_args()
    base = Path(__file__).resolve().parent
    compose = [
        "docker",
        "compose",
        "-p",
        f"agent-core-release-{uuid.uuid4().hex[:12]}",
        "-f",
        str(base / "compose.yaml"),
        "-f",
        str(base / "release-check.yaml"),
        "--profile",
        "*",
    ]
    env = dict(os.environ, BASELINE_IMAGE=args.baseline, CANDIDATE_IMAGE=args.candidate, CORE_CHECK_USER=args.user)

    def call(*args, capture=False):
        return subprocess.run(
            [*compose, *args], env=env, text=True, check=True, stdout=subprocess.PIPE if capture else None
        ).stdout

    try:
        call("up", "--wait", "db", "fixture")
        call(
            "exec",
            "-T",
            "db",
            "psql",
            "-U",
            "postgres",
            "-c",
            "INSERT INTO agent_sessions(id,status) VALUES(609,'succeeded')",
        )
        call("run", "--rm", "-T", "verifier", "prepare")
        call("up", "-d", "candidate")
        call("run", "--rm", "-T", "verifier", "probe")
        call("exec", "-T", "candidate", "/usr/local/bin/logos-agent-api", "--healthcheck")
        call("stop", "--timeout", "8", "candidate")
        cid = call("ps", "-aq", "candidate", capture=True).strip()
        code = subprocess.check_output(["docker", "inspect", "-f", "{{.State.ExitCode}}", cid], text=True).strip()
        if code != "0":
            raise RuntimeError(f"Core stopped with exit {code}")
    finally:
        call("down", "-v")


if __name__ == "__main__":
    if sys.argv[1:] == ["prepare"]:
        prepare()
    elif sys.argv[1:] == ["probe"]:
        probe()
    else:
        run()
