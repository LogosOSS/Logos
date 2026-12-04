"""Replay the session image's entrypoint against local Git, CLI and identity fixtures in Docker."""

import argparse
import http.server
import json
import os
import pathlib
import shlex
import shutil
import signal
import socket
import ssl
import subprocess
import tempfile
import threading
import time

PATH = pathlib.Path
FIXTURE = PATH("/tmp/workspace-peer")
REPO = FIXTURE / "upstream.git"
ARTIFACTS = PATH("/workspace/artifacts")
STATE = PATH("/workspace/state")
BRANCH = "logos/agent/replay"
CREDENTIAL = "local-fixture-credential"


def git(*args):
    return subprocess.check_output(["git", *map(str, args)], stderr=subprocess.PIPE, text=True).strip()


def prepare_peer():
    if socket.gethostbyname("api.github.com") != "127.0.0.1":
        raise RuntimeError("run in an isolated container with the fixture hostname bound to loopback")
    FIXTURE.mkdir()
    git("init", "--bare", "-b", "main", REPO)
    seed = FIXTURE / "seed"
    git("init", "-b", "main", seed)
    (seed / "README.md").write_text("Workspace replay\n")
    git("-C", seed, "add", ".")
    git("-C", seed, "-c", "user.name=Replay", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Seed")
    git("-C", seed, "push", str(REPO), "main")
    binary = FIXTURE / "claude"
    binary.write_text(
        "#!/bin/sh\nset -eu\ntest -z \"${GITHUB_TOKEN:-}\"\nprintf 'Replay edit\\n' > note.txt\n"
        "cat /tmp/workspace-peer/events.jsonl\n"
    )
    binary.chmod(0o755)
    installed = PATH("/opt/logos-workspace-tools/node_modules/.bin")
    if installed.is_mount():
        (installed / "claude").symlink_to(binary)
    records = [{"type": "system", "subtype": "init", "session_id": "fixture", "model": "offline"}]
    for i in range(32):
        records.append(
            {
                "type": "assistant",
                "parent_tool_use_id": None,
                "session_id": "fixture",
                "uuid": str(i),
                "message": {
                    "role": "assistant",
                    "id": str(i),
                    "model": "offline",
                    "content": [{"type": "text", "text": f"Replay message {i}"}],
                },
            }
        )
    records.append(
        {
            "type": "result",
            "subtype": "success",
            "usage": {"input_tokens": 11, "cache_creation_input_tokens": 2, "output_tokens": 7},
            "total_cost_usd": 0.001,
        }
    )
    (FIXTURE / "events.jsonl").write_text("".join(json.dumps(x) + "\n" for x in records))
    cert, key = FIXTURE / "cert.pem", FIXTURE / "key.pem"
    subprocess.run(
        [
            "openssl",
            "req",
            "-x509",
            "-newkey",
            "rsa:2048",
            "-nodes",
            "-days",
            "1",
            "-subj",
            "/CN=api.github.com",
            "-addext",
            "subjectAltName=DNS:api.github.com",
            "-keyout",
            key,
            "-out",
            cert,
        ],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        check=True,
    )

    class Identity(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            if self.path != "/user" or self.headers.get("Authorization") != "Bearer " + CREDENTIAL:
                self.send_error(403)
                return
            body = b'{"login":"LogosOSSAgent"}'
            self.send_response(200)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, *_):
            pass

    server = http.server.ThreadingHTTPServer(("127.0.0.1", 443), Identity)
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain(cert, key)
    server.socket = tls.wrap_socket(server.socket, server_side=True)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server


def sample(command, env):
    with tempfile.TemporaryFile() as logs:
        started = time.monotonic_ns()
        process = subprocess.Popen(command, env=env, stdout=logs, stderr=subprocess.STDOUT)

        finished = threading.Event()
        high_water = [0]
        status_path = PATH(f"/proc/{process.pid}/status")

        def sample_rss():
            while not finished.is_set():
                try:
                    for line in status_path.read_text().splitlines():
                        if line.startswith("VmHWM:"):
                            high_water[0] = max(high_water[0], int(line.split()[1]))
                            break
                except (FileNotFoundError, ProcessLookupError):
                    break
                finished.wait(0.001)

        observer = threading.Thread(target=sample_rss)
        observer.start()

        def timed_out(*_):
            process.kill()

        signal.signal(signal.SIGALRM, timed_out)
        signal.alarm(45)
        try:
            _, status, usage = os.wait4(process.pid, 0)
        finally:
            elapsed = (time.monotonic_ns() - started) / 1e6
            finished.set()
            observer.join()
            signal.alarm(0)
        process.returncode = os.waitstatus_to_exitcode(status)
        if process.returncode:
            logs.seek(0)
            raise RuntimeError(logs.read().decode(errors="replace")[-6000:])
    result = json.loads((ARTIFACTS / "result.json").read_text())
    assert result["error"] is None
    return result, {
        "wall_ms": elapsed,
        "cpu_ms": 1000 * (usage.ru_utime + usage.ru_stime),
        "max_rss_kib": usage.ru_maxrss,
        "process_hwm_kib": high_water[0],
    }


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--command", required=True)
    parser.add_argument("--rounds", type=int, default=10)
    parser.add_argument("--label", required=True)
    args = parser.parse_args()
    os.environ["GIT_CONFIG_NOSYSTEM"] = "1"
    os.environ["GIT_CONFIG_GLOBAL"] = "/dev/null"
    with prepare_peer():
        STATE.mkdir(parents=True, exist_ok=True)
        ARTIFACTS.mkdir(parents=True, exist_ok=True)
        PATH("/logos/ssh_known_hosts").touch()
        env = {
            **os.environ,
            "PATH": str(FIXTURE) + os.pathsep + os.environ["PATH"],
            "HOME": "/workspace/.home",
            "LOGOS_ARTIFACT_DIR": str(ARTIFACTS),
            "LOGOS_STATE_DIR": str(STATE),
            "LOGOS_SESSION_TASK": "Write an offline fixture note.",
            "LOGOS_SESSION_BRANCH": BRANCH,
            "LOGOS_REPO_URL": REPO.as_uri(),
            "LOGOS_SESSION_REPOSITORY_BRANCH": "main",
            "SSL_CERT_FILE": str(FIXTURE / "cert.pem"),
            "GIT_TERMINAL_PROMPT": "0",
        }
        for n in range(-1, args.rounds):
            checkout = PATH("/workspace/repo")
            if checkout.exists():
                shutil.rmtree(checkout)
            git("--git-dir", REPO, "update-ref", "-d", "refs/heads/" + BRANCH)
            prepared = {}
            snap = {}
            for phase in ("ssh-trust", "prepare", "agent", "snapshot", "finalize"):
                params = {**env, "LOGOS_SESSION_PHASE": phase}
                if phase in ("snapshot", "finalize"):
                    params.update(
                        GITHUB_TOKEN=CREDENTIAL,
                        LOGOS_SESSION_CHECKOUT_SHA=prepared["checkout_sha"],
                        LOGOS_SESSION_BRANCH_SHA=prepared["checkout_branch_sha"],
                        LOGOS_SESSION_COMPARISON_SHA=prepared["checkout_comparison_sha"],
                    )
                if phase == "agent":
                    params["ANTHROPIC_BASE_URL"] = "http://127.0.0.1/offline"
                if phase == "finalize":
                    params.update(
                        LOGOS_SESSION_VERIFIED_TREE=snap["candidate_tree"],
                        LOGOS_SESSION_VERIFICATION="passed",
                        LOGOS_SESSION_PR_BASE_BRANCH="main",
                    )
                result, metrics = sample(shlex.split(args.command), params)
                if phase == "prepare":
                    prepared = result
                    assert prepared["checkout_sha"] == git("--git-dir", REPO, "rev-parse", "main")
                if phase == "agent":
                    assert (result["tokens_in"], result["tokens_out"], result["cost_usd"]) == (13, 7, 0.001)
                    messages = json.loads((ARTIFACTS / "messages.json").read_text())
                    assert len(messages["messages"]) == 32 and messages["messages"][-1]["text"] == "Replay message 31"
                if phase == "snapshot":
                    snap = result
                    assert snap["candidate_paths"] == ["note.txt"]
                if phase == "finalize":
                    assert result["published_tree"] == snap["candidate_tree"] and result["files_changed"] == 1
                    assert git("--git-dir", REPO, "rev-parse", BRANCH) == result["pushed_sha"]
                    assert git("--git-dir", REPO, "rev-parse", BRANCH + "^") == prepared["checkout_sha"]
                if n >= 0:
                    print(json.dumps({"implementation": args.label, "round": n, "phase": phase, **metrics}), flush=True)


if __name__ == "__main__":
    main()
