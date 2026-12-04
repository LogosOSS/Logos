"""Measure delivery and reconciliation of assigned repository replies through the real worker process."""

import argparse
import contextlib
import json
import os
import pathlib
import re
import shlex
import signal
import socket
import ssl
import subprocess
import threading
import time
import uuid

from worker_replay import KEY, ROOT, CoreServer, Daemon, Engine, Handler, serve

GITHUB_KEY = "local-repository-fixture"
BODY = "Checked the fixture. " * 120


class GitHub(Handler):
    protocol_version = "HTTP/1.1"
    disable_nagle_algorithm = True

    def request_id(self):
        if self.headers.get("Authorization") != "Bearer " + GITHUB_KEY:
            raise ValueError("incorrect fixture credential")
        match = re.fullmatch(r"/repos/example/project/issues/(\d+)/comments(?:\?.*)?", self.path)
        if not match:
            raise ValueError("unexpected fixture path")
        return int(match.group(1))

    def do_GET(self):
        if self.path == "/user":
            self.respond({"login": "fixture-bot"})
            return
        sid = self.request_id()
        marker = f"<!-- logos answer {sid} -->"
        authors = ["unrelated"] + (["fixture-bot"] if sid % 2 else [])
        self.respond([{"body": marker, "user": {"login": name}} for name in authors])

    def do_POST(self):
        sid = self.request_id()
        msg = json.loads(self.read_body())["body"]
        expected = (
            f"{BODY.strip()}\n\n<!-- logos answer {sid} -->\n\n"
            f"<sub>🤖 Written by fixture-bot with the model `offline` · Logos agent session {sid}</sub>"
        )
        with self.server.state.lock:
            if sid % 2 or sid in self.server.state.posted or msg != expected:
                raise ValueError("duplicate or incorrect comment")
            self.server.state.posted.add(sid)
        self.respond({"html_url": f"https://github.com/example/project/issues/{sid}#fixture"}, 201)


class Peer(Handler):
    protocol_version = "HTTP/1.1"
    disable_nagle_algorithm = True

    def do_POST(self):
        if self.headers.get("Authorization") != "Bearer " + KEY or self.headers.get("X-Logos-Worker") != "fixture":
            self.respond({}, 401)
            return
        uuid.UUID(self.headers["X-Logos-Installation"])
        op = self.path.rsplit("/", 1)[-1]
        args = json.loads(self.read_body())
        state = self.server.state
        with state.lock:
            if op == "heartbeat":
                if args["ready"]:
                    state.ready = True
                elif state.ready:
                    state.stopped = True
                value = {"last_contact": "2026-01-01T00:00:00Z", "commands": []}
            elif op == "sessions_owing_a_reply":
                # Both implementations start maintenance separately from the ready heartbeat.
                value = [
                    {"id": sid, "reply_target": f"issue:{sid}", "reply_attempts": 0}
                    for sid in range(1, state.count + 1)
                    if sid not in state.finished
                ][:20]
            elif op == "get_session":
                sid = int(args["session_id"])
                state.started[sid] = time.monotonic_ns()
                value = {
                    "id": sid,
                    "worker_id": "fixture",
                    "trigger_kind": "issue",
                    "trigger_ref": f"issue-{sid}",
                    "reply_target": f"issue:{sid}",
                    "no_push": False,
                    "status": "succeeded",
                    "repo_slug": "example/project",
                    "repo_url": "https://github.com/example/project.git",
                    "team_repository_id": 42,
                    "model": "offline",
                }
            elif op == "record_reply_attempt":
                sid = int(args["session_id"])
                if args["delivered"] is not True or (sid % 2 == 0) != (sid in state.posted):
                    raise ValueError(f"incorrect result for {sid}")
                now = time.monotonic_ns()
                state.finished[sid] = now
                state.rows.append(
                    {
                        "phase": "delivered" if sid % 2 == 0 else "reconciled",
                        "session_id": sid,
                        "wall_ms": (now - state.started[sid]) / 1e6,
                    }
                )
                value = None
            elif op == "add_event":
                value = None
            elif op in ("has_waiting_remote_sessions", "claim_session"):
                value = False if op == "has_waiting_remote_sessions" else None
            elif op in ("agent_key_id", "get_controls", "next_queued_session"):
                value = None
            elif self.path.endswith("/capacity/snapshot"):
                value = {"worker_stats": [], "models": []}
            else:
                value = []
            if len(state.finished) == state.count and state.ready:
                state.done.set()
        self.respond(value)


class State:
    def __init__(self, count):
        self.count = count
        self.lock = threading.Lock()
        self.done = threading.Event()
        self.ready = self.stopped = False
        self.started, self.finished = {}, {}
        self.posted, self.rows = set(), []


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--command", required=True)
    parser.add_argument("--label", required=True)
    parser.add_argument("--count", type=int, default=20, choices=range(2, 21))
    args = parser.parse_args()
    if socket.gethostbyname("api.github.com") != "127.0.0.1":
        raise RuntimeError("run in an isolated container with GitHub mapped to loopback")
    ROOT.mkdir()
    sock = ROOT / "engine.sock"
    cert, key = ROOT / "cert.pem", ROOT / "cert-key.pem"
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
            "/CN=fixture",
            "-addext",
            "subjectAltName=IP:127.0.0.1,DNS:api.github.com",
            "-keyout",
            key,
            "-out",
            cert,
        ],
        check=True,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    (ROOT / "key").write_text(KEY)
    artifacts = ROOT / "artifacts"
    for sid in range(1, args.count + 1):
        (artifacts / str(sid)).mkdir(parents=True)
        (artifacts / str(sid) / "reply.md").write_text(BODY)
    with contextlib.ExitStack() as stack:
        engine = stack.enter_context(Daemon(str(sock), Engine))
        engine.volumes = {}
        core = stack.enter_context(CoreServer(("127.0.0.1", 0), Peer))
        github = stack.enter_context(CoreServer(("127.0.0.1", 443), GitHub))
        core.state = github.state = state = State(args.count)
        tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        tls.load_cert_chain(cert, key)
        for peer in (core, github):
            peer.socket = tls.wrap_socket(peer.socket, server_side=True)
        for peer in (core, github, engine):
            serve(peer)
        env = {
            **os.environ,
            "LOGOS_AGENT_CORE_URL": f"https://127.0.0.1:{core.server_port}/api/agent",
            "LOGOS_AGENT_DOCKER_SOCKET": str(sock),
            "LOGOS_AGENT_WORKER_KEY_FILE": str(ROOT / "key"),
            "LOGOS_AGENT_WORKER_ID": "fixture",
            "LOGOS_AGENT_ENVIRONMENT": "replay",
            "SSL_CERT_FILE": str(cert),
            "LOGOS_AGENT_ARTIFACT_ROOT": str(artifacts),
            "LOGOS_AGENT_IDENTITY_DIR": str(ROOT / "identity"),
            "LOGOS_AGENT_GITHUB_LOGIN": "fixture-bot",
            "LOGOS_AGENT_GITHUB_TOKEN": GITHUB_KEY,
        }
        with (ROOT / "worker.log").open("w+") as logs:
            proc = subprocess.Popen(shlex.split(args.command), env=env, stdout=logs, stderr=subprocess.STDOUT)
            for _ in range(600):
                if state.done.wait(0.1) or proc.poll() is not None:
                    break
            if not state.done.is_set():
                proc.kill()
                proc.wait()
                logs.seek(0)
                raise RuntimeError(
                    f"ready={state.ready}, started={list(state.started)}, "
                    f"done={list(state.finished)}\n{logs.read()[-5000:]}"
                )
            rss = next(
                int(i.split()[1])
                for i in pathlib.Path(f"/proc/{proc.pid}/status").read_text().splitlines()
                if i.startswith("VmHWM:")
            )
            stat = pathlib.Path(f"/proc/{proc.pid}/stat").read_text().split(") ", 1)[1].split()
            cpu = (int(stat[11]) + int(stat[12])) / os.sysconf("SC_CLK_TCK")
            proc.send_signal(signal.SIGTERM)
            proc.wait(12)
            if proc.returncode or not state.stopped:
                raise RuntimeError("worker failed to unregister")
        for r in state.rows:
            print(json.dumps({"implementation": args.label, **r}))
        batch_s = (max(state.finished.values()) - min(state.started.values())) / 1e9
        print(
            json.dumps(
                {
                    "implementation": args.label,
                    "phase": "batch",
                    "sessions_s": args.count / batch_s,
                    "cpu_s": cpu,
                    "peak_rss_kib": rss,
                    "sessions": args.count,
                    "comments": len(state.posted),
                }
            )
        )


if __name__ == "__main__":
    main()
