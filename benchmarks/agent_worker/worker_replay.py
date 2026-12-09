"""Measure the dedicated worker process over HTTPS with an in-memory Docker Engine on a Unix socket."""

import argparse
import http.server
import json
import os
import pathlib
import shlex
import signal
import socketserver
import ssl
import subprocess
import threading
import time
import urllib.parse
import uuid
from collections import Counter

ROOT = pathlib.Path("/tmp/worker-replay")
KEY = "worker-replay-only-key-00000000000"
MESSAGES = b'{"messages":[{"id":"sample","actor":"main","text":"Local fixture"}],"omitted":0}'
IMAGE = bytes(range(256)) * 256


class Handler(http.server.BaseHTTPRequestHandler):
    def handle(self):
        try:
            super().handle()
        except (BrokenPipeError, ConnectionResetError):
            pass

    def read_body(self):
        return self.rfile.read(int(self.headers.get("Content-Length", 0)))

    def respond(self, obj, code=200):
        body = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_):
        pass


class Engine(Handler):
    def do_GET(self):
        path = urllib.parse.urlsplit(self.path).path.removeprefix("/v1.45")
        if path == "/info":
            self.respond({"ID": "replay-engine", "MemTotal": 8192 * 1024**2})
        elif path == "/containers/json":
            self.respond([])
        elif path == "/system/df":
            self.respond({"Volumes": []})
        elif path.startswith("/volumes/") and path.removeprefix("/volumes/") in self.server.volumes:
            self.respond(self.server.volumes[path.removeprefix("/volumes/")])
        elif path == "/_ping" or path.startswith("/images/"):
            self.respond({})
        elif path.startswith("/networks/"):
            self.respond({"Internal": path.endswith("logos-agent-net")})
        else:
            self.respond({"message": "missing"}, 404)

    def do_POST(self):
        obj = json.loads(self.read_body())
        if self.path != "/v1.45/volumes/create":
            self.respond({"message": "unimplemented"}, 400)
            return
        self.server.volumes[obj["Name"]] = obj
        self.respond(obj, 201)


class Daemon(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
    daemon_threads = True


class CoreServer(http.server.ThreadingHTTPServer):
    request_queue_size = 64


class Core(Handler):
    protocol_version = "HTTP/1.1"
    disable_nagle_algorithm = True

    def do_POST(self):
        server = self.server
        path, _, query = self.path.partition("?")
        if (
            self.headers.get("Authorization") != "Bearer " + KEY
            or self.headers.get("X-Logos-Worker") != "fixture"
            or self.headers.get("X-Logos-Environment") != "replay"
        ):
            self.respond({}, 401)
            return
        uuid.UUID(self.headers["X-Logos-Installation"])
        body = self.read_body()
        with server.state_lock:
            server.calls[
                path.split("/worker/v1/")[-1].split("/replies/")[0] if "/replies/" not in path else "replies"
            ] += 1
        if path.endswith("/heartbeat"):
            report = json.loads(body)
            resources = report["resources"]
            assert resources["host_mb"] == 8192 and resources["budget_mb"] == 4096
            now = time.monotonic_ns()
            if server.registered is None:
                assert not report["ready"]
                server.registered = now
            batch = []
            with server.state_lock:
                if report["ready"] and server.batches < server.max_batches:
                    if server.ready is None:
                        server.ready = now
                    for i in range(8):
                        op = "screenshot" if i % 2 else "messages"
                        uid = str(uuid.uuid4())
                        args = {"session_id": 1}
                        if op == "screenshot":
                            args["name"] = "sample.png"
                        server.sent[uid] = (now, op, server.batches)
                        batch.append({"id": uid, "operation": op, "arguments": args})
                    server.batches += 1
                if server.ready is not None and not report["ready"]:
                    server.stopped = True
            self.respond({"last_contact": "2026-01-01T00:00:00Z", "commands": batch})
        elif "/replies/" in path:
            uid = path.rsplit("/", 1)[1]
            with server.state_lock:
                start, op, batch = server.sent[uid]
                assert query == "code=200" and body == (IMAGE if op == "screenshot" else MESSAGES)
                server.samples.append({"phase": op, "batch": batch, "wall_ms": (time.monotonic_ns() - start) / 1e6})
                if len(server.samples) == 8 * server.max_batches:
                    server.done.set()
            self.respond(None)
        elif path.endswith("/capacity/snapshot"):
            self.respond({"worker_stats": [], "models": []})
        elif path.endswith("/volumes/pending"):
            self.respond([])
        elif "/store/" in path:
            operation = path.rsplit("/", 1)[1]
            if operation in ("has_waiting_remote_sessions", "claim_session"):
                self.respond(False if operation.startswith("has_") else None)
            elif operation in ("agent_key_id", "get_controls", "next_queued_session"):
                self.respond(None)
            else:
                self.respond([])
        else:
            self.respond({}, 404)


def serve(server):
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--command", required=True)
    parser.add_argument("--label", required=True)
    parser.add_argument("--batches", type=int, default=3)
    args = parser.parse_args()
    ROOT.mkdir()
    sock = ROOT / "engine.sock"
    cert, key = ROOT / "cert.pem", ROOT / "key.pem"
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
            "/CN=localhost",
            "-addext",
            "subjectAltName=IP:127.0.0.1",
            "-keyout",
            key,
            "-out",
            cert,
        ],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        check=True,
    )
    (ROOT / "key").write_text(KEY)
    artifacts = ROOT / "artifacts"
    (artifacts / "1/screenshots").mkdir(parents=True)
    (artifacts / "1/messages.json").write_bytes(MESSAGES)
    (artifacts / "1/screenshots/sample.png").write_bytes(IMAGE)
    with Daemon(str(sock), Engine) as engine, CoreServer(("127.0.0.1", 0), Core) as core:
        engine.volumes = {}
        core.batches = 0
        core.max_batches = args.batches
        core.samples = []
        core.stopped = False
        core.registered = core.ready = None
        core.sent = {}
        core.calls = Counter()
        core.done = threading.Event()
        core.state_lock = threading.Lock()
        tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        tls.load_cert_chain(cert, key)
        core.socket = tls.wrap_socket(core.socket, server_side=True)
        serve(engine)
        serve(core)
        env = {
            **os.environ,
            "LOGOS_AGENT_CORE_URL": "https://127.0.0.1:%s/api/agent" % core.server_port,
            "LOGOS_AGENT_DOCKER_SOCKET": str(sock),
            "LOGOS_AGENT_WORKER_KEY_FILE": str(ROOT / "key"),
            "LOGOS_AGENT_WORKER_ID": "fixture",
            "LOGOS_AGENT_ENVIRONMENT": "replay",
            "SSL_CERT_FILE": str(cert),
            "LOGOS_AGENT_ARTIFACT_ROOT": str(artifacts),
            "LOGOS_AGENT_IDENTITY_DIR": str(ROOT / "identity"),
        }
        start = time.monotonic_ns()
        with (ROOT / "daemon.log").open("w+") as logs:
            process = subprocess.Popen(shlex.split(args.command), env=env, stdout=logs, stderr=subprocess.STDOUT)
            for _ in range((args.batches + 3) * 60):
                if core.done.wait(0.1) or process.poll() is not None:
                    break
            if not core.done.is_set():
                process.kill()
                process.wait()
                logs.seek(0)
                raise RuntimeError(
                    f"Worker replay did not finish: registered={core.registered is not None}, "
                    f"ready={core.ready is not None}, batches={core.batches}, replies={len(core.samples)}, "
                    f"calls={dict(core.calls)}\n{logs.read()[-6000:]}"
                )
            status = {}
            for line in pathlib.Path(f"/proc/{process.pid}/status").read_text().splitlines():
                if line.startswith(("VmRSS:", "VmHWM:")):
                    name, value = line.split(":")
                    status[name + "_kib"] = int(value.split()[0])
            stat = pathlib.Path(f"/proc/{process.pid}/stat").read_text().split(") ", 1)[1].split()
            cpu_s = (int(stat[11]) + int(stat[12])) / os.sysconf("SC_CLK_TCK")
            shutdown = time.monotonic_ns()
            process.send_signal(signal.SIGTERM)
            process.wait(12)
            if process.returncode != 0 or not core.stopped:
                logs.seek(0)
                raise RuntimeError(logs.read()[-5000:])
        for row in core.samples:
            print(json.dumps({"implementation": args.label, **row}))
        print(
            json.dumps(
                {
                    "implementation": args.label,
                    "phase": "lifecycle",
                    "register_ms": (core.registered - start) / 1e6,
                    "ready_ms": (core.ready - start) / 1e6,
                    "shutdown_ms": (time.monotonic_ns() - shutdown) / 1e6,
                    "cpu_s": cpu_s,
                    "peer_calls": dict(core.calls),
                    **status,
                }
            )
        )


if __name__ == "__main__":
    main()
