"""Verify the Dev core through its published loopback TLS listener before completing a rollout."""

import json
import re
import subprocess
import sys
import time


def command(args, timeout):
    return subprocess.run(args, capture_output=True, timeout=timeout, check=False)


def wait_for_core():
    deadline = time.monotonic() + 120
    result = "no response"
    while (remaining := deadline - time.monotonic()) > 0:
        try:
            port = command(["docker", "port", "traefik", "443/tcp"], min(3, remaining)).stdout.splitlines()
            if not port:
                raise ValueError("published port missing")
            https_port = int(port[0].rsplit(b":", 1)[-1])
            probe = command(
                [
                    "curl",
                    "--silent",
                    "--insecure",
                    "--noproxy",
                    "*",
                    "--max-time",
                    "4",
                    "--write-out",
                    "\n%{http_code}",
                    f"https://127.0.0.1:{https_port}/health",
                ],
                min(5, remaining),
            )
            body, _, code = probe.stdout.rpartition(b"\n")
            result = f"HTTP {int(code)}" if code.isdigit() else "no HTTP status"
            if not probe.returncode and code in (b"200", b"503"):
                health = json.loads(body)
                if isinstance(health, dict):
                    state = (health.get("status"), health.get("local_models"), health.get("cloud_models"))
                    if code == b"200" and state in (("UP", "UP", "UP"), ("UP", "UP", "DOWN")):
                        print("Orchestrator ready. Routed /health reports UP.")
                        return True
                    if code == b"503" and state in (
                        ("DEGRADED", "DOWN", "UP"),
                        ("DEGRADED", "DOWN", "DEGRADED"),
                        ("DEGRADED", "UP", "DEGRADED"),
                        ("DEGRADED", "UP", "DOWN"),
                    ):
                        print(f"Orchestrator ready. /health reports DEGRADED (local={state[1]}, cloud={state[2]}).")
                        return True
                    if code == b"503" and state == ("DOWN", "DOWN", "UP"):
                        print("Orchestrator ready. Cloud inventory is available. Local models are offline.")
                        return True
                    if code == b"503" and state == ("DOWN", "DOWN", "DOWN"):
                        # The same public response covers an empty deployment and failed inventory reads.
                        read_inventory = (
                            "from logos.dbutils.dbmanager import DBManager\n"
                            "with DBManager() as db:\n"
                            "    db.list_local_providers()\n    db.get_all_deployments()"
                        )
                        db = command(
                            ["docker", "exec", "logos-orchestrator", "timeout", "20", "python", "-c", read_inventory],
                            min(25, max(0.1, deadline - time.monotonic())),
                        )
                        if db.returncode == 0:
                            print("Orchestrator ready. No models are available. Both inventory reads succeeded.")
                            return True
                        result = "HTTP 503, inventory read failed"
        except (OSError, ValueError, subprocess.TimeoutExpired):
            result = "probe or inventory check unavailable"
        time.sleep(min(4, max(0, deadline - time.monotonic())))
    print(f"Orchestrator readiness timed out after 120 seconds ({result}).", file=sys.stderr)
    return False


def report_startup():
    for name in ("traefik", "logos-rate-gateway", "logos-orchestrator", "logos-db"):
        fmt = "state={{.State.Status}} exit={{.State.ExitCode}} oom={{.State.OOMKilled}} restarts={{.RestartCount}}"
        try:
            status = command(["docker", "inspect", "--format", fmt, name], 3)
            print(name, status.stdout.decode().strip() if status.returncode == 0 else "unavailable", file=sys.stderr)
        except (OSError, subprocess.TimeoutExpired):
            print(name, "unavailable", file=sys.stderr)
    try:
        direct = command(
            [
                "docker",
                "exec",
                "logos-orchestrator",
                "curl",
                "--silent",
                "--noproxy",
                "*",
                "--max-time",
                "3",
                "--output",
                "/dev/null",
                "--write-out",
                "%{http_code}",
                "http://127.0.0.1:8080/health",
            ],
            5,
        )
        code = direct.stdout if direct.returncode == 0 else b""
        status = f"HTTP {int(code)}" if re.fullmatch(rb"[1-5]\d\d", code) else "unreachable"
    except (OSError, subprocess.TimeoutExpired):
        status = "unreachable"
    print("Container /health:", status, file=sys.stderr)
    # Print fixed startup markers and filtered traceback fields. Never expose raw logs or request data.
    try:
        logs = command(["docker", "logs", "--tail", "300", "logos-orchestrator"], 5)
        markers = (
            "Started server process",
            "Waiting for application startup",
            "Initializing Request Pipeline",
            "Scheduler: ClassificationCorrectingScheduler",
            "Loading embedding model",
            "Nightly benchmark scheduler started",
            "Request Pipeline Initialized",
            "Application startup complete",
        )
        milestone, safe = "none in recent logs", []
        for line in (logs.stdout + b"\n" + logs.stderr).decode(errors="replace").splitlines():
            for marker in markers:
                if marker in line:
                    milestone = marker
            frame = re.fullmatch(r'\s*File "/app/src/(logos/[\w/]+\.py)", line (\d+)(?:, in [\w.<>]+)?', line)
            error = re.match(
                r"^\s*(?:[\w.]+\.)?(ImportError|ModuleNotFoundError|RuntimeError|ValueError|"
                r"TypeError|OSError|OperationalError|ConnectionError|TimeoutError|HTTPError|"
                r"HfHubHTTPError|LocalEntryNotFoundError|RepositoryNotFoundError|GatedRepoError|"
                r"SyntaxError|AttributeError|NameError):",
                line,
            )
            if frame:
                safe.append(f"{frame[1]}:{frame[2]}")
            if error:
                label = error[1]
                if re.search(r"https?://huggingface\.co/", line, re.I):
                    status = re.match(r"\s*([45]\d\d)\b", line[error.end() :])
                    label += " host=huggingface.co" + (f" HTTP {status[1]}" if status else "")
                safe.append(label)
        print("Last startup marker:", milestone, file=sys.stderr)
        for label in safe[-16:]:
            print(label, file=sys.stderr)
    except (OSError, subprocess.TimeoutExpired):
        print("Startup diagnostics unavailable.", file=sys.stderr)


if __name__ == "__main__" and not wait_for_core():
    report_startup()
    sys.exit(1)
