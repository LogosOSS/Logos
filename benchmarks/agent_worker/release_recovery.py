"""Crash and recover the real worker while the real workspace command is active inside an offline fixture."""

import json
import os
import pathlib
import signal
import ssl
import struct
import subprocess
import sys
import threading
import time
import urllib.parse
import uuid

from worker_replay import KEY, CoreServer, Daemon, Engine, Handler, serve

ROOT = pathlib.Path("/tmp/worker-release")
ART = ROOT / "artifacts"
STATE = ROOT / "state"
CHECKOUT = pathlib.Path("/workspace")
MODEL = pathlib.Path("/opt/logos-workspace-tools/node_modules/.bin/claude")
WORKER = "/fixture/worker"
WORKSPACE = "/fixture/workspace"
FIXED_IMAGE = "logos-release-test:fixture"


def wait_for(predicate, processes, logs):
    for _ in range(250):
        if predicate():
            return
        if any(p.poll() is not None for p in processes):
            break
        time.sleep(0.1)
    logs.flush()
    raise RuntimeError(f"release condition was not reached: {logs.name}\n{pathlib.Path(logs.name).read_text()[-3000:]}")


class ReleaseCore(Handler):
    def do_POST(self):
        path = urllib.parse.urlsplit(self.path).path.rsplit("/", 1)[-1]
        args = json.loads(self.read_body())
        s = self.server
        if (
            self.headers.get("Authorization") != "Bearer " + KEY
            or self.headers.get("X-Logos-Worker") != "fixture"
            or self.headers.get("X-Logos-Environment") != "replay"
        ):
            self.respond({}, 401)
            return
        owner = str(uuid.UUID(self.headers["X-Logos-Installation"]))
        with s.lock:
            s.owners.add(owner)
            if path == "heartbeat":
                s.heartbeats.append(args["ready"])
                commands = []
                if args["ready"] and s.row["status"] == "succeeded" and s.evidence_request is None:
                    s.evidence_request = str(uuid.uuid4())
                    commands.append(
                        {
                            "id": s.evidence_request,
                            "operation": "assessment",
                            "arguments": {"session_id": 1, "kind": "fleet", "checkout": True},
                        }
                    )
                result = {"last_contact": "2026-01-01T00:00:00Z", "commands": commands}
            elif path == s.evidence_request:
                assert self.path.endswith("?code=200")
                assert args["document"] == {"packages": ["offline-fixture"]}
                expected = json.loads((STATE / "1/checkout_baseline.json").read_text())["checkout_sha"]
                assert args["checkout_sha"] == expected
                s.received_evidence = True
                result = None
            elif path == "sessions_in_status":
                result = [s.row] if s.row["status"] == args["status"] else []
            elif path == "get_session":
                assert args["session_id"] == 1
                result = s.row
            elif path == "get_workspace":
                assert args["workspace_id"] == 1
                result = {"id": 1, "name": "fixture", "base_branch": "main", "volume_name": "logos_agent_ws_test"}
            elif path == "transition_session":
                assert args.get("expected_status", s.row["status"]) == s.row["status"]
                s.row.update(args, status=args["target"])
                if args["target"] == "running":
                    s.row.update(active_since="2026-01-01T00:00:03.250000Z", active_seconds=1.5)
                s.transitions.append(args["target"])
                result = True
            elif path == "snapshot":
                result = {"worker_stats": [], "models": []}
            elif path == "agent_key_id":
                result = 1
            elif path == "reachable_deployments":
                result = [{"model_name": "offline", "model_id": 4, "provider_id": 1, "provider_type": "node"}]
            elif path in (
                "get_controls",
                "last_session_branch",
                "get_instructions",
                "next_queued_session",
                "claim_session",
            ):
                result = None
            elif path == "has_waiting_remote_sessions":
                result = False
            elif path in (
                "update_session_usage",
                "record_session_activity",
                "record_memory_peaks",
                "add_event",
                "update_session",
            ):
                result = None
            elif path in (
                "pending",
                "sessions_awaiting_checks",
                "sessions_owing_a_replacement",
                "sessions_owing_a_reply",
                "disposable_workspaces",
            ):
                result = []
            else:
                self.respond({"unexpected": path}, 400)
                s.unexpected.add(path)
                return
            self.respond(result)


class Child:
    def __init__(self, phase, job):
        self.phase = phase
        self.labels = job["Labels"]
        self.env = dict(pair.split("=", 1) for pair in job["Env"])
        self.proc = None
        self.log = (ROOT / f"{phase}.log").open("wb")

    def state(self):
        if not self.proc:
            return "created", 0
        code = self.proc.poll()
        return ("running", 0) if code is None else ("exited", code)

    def start(self):
        assert self.proc is None
        env = {
            "PATH": "/usr/local/bin:/usr/bin:/bin",
            "HOME": "/workspace/.home",
            **self.env,
            "LOGOS_ARTIFACT_DIR": str(ART / "1"),
            "LOGOS_STATE_DIR": str(STATE / "1"),
        }
        if os.environ.get("GOCOVERDIR"):
            env["GOCOVERDIR"] = os.environ["GOCOVERDIR"]
        self.proc = subprocess.Popen([WORKSPACE], env=env, cwd=CHECKOUT, stdout=self.log, stderr=subprocess.STDOUT)


class ReleaseEngine(Engine):
    def parts(self):
        return urllib.parse.urlsplit(self.path).path.removeprefix("/v1.45").split("/")[1:]

    def do_GET(self):
        parts = self.parts()
        children = self.server.children
        if parts == ["containers", "json"]:
            filters = json.loads(urllib.parse.parse_qs(urllib.parse.urlsplit(self.path).query)["filters"][0])
            assert len(filters["label"]) == 2 and "logos.agent.managed=true" in filters["label"]
            self.respond(
                [
                    {"Id": cid, "State": child.state()[0], "Labels": child.labels}
                    for cid, child in list(children.items())
                ]
            )
        elif len(parts) == 3 and parts[0] == "containers" and parts[1] in children:
            child = children[parts[1]]
            if parts[2] == "json":
                status, code = child.state()
                self.respond({"State": {"Status": status, "ExitCode": code}})
            elif parts[2] == "stats":
                self.respond({"memory_stats": {"usage": 1048576}})
            elif parts[2] == "logs":
                child.log.flush()
                body = pathlib.Path(child.log.name).read_bytes()[-8192:]
                self.send_response(200)
                self.send_header("Content-Length", str(len(body) + 8))
                self.end_headers()
                self.wfile.write(struct.pack(">BxxxI", 1, len(body)) + body)
            else:
                self.respond({}, 404)
        else:
            super().do_GET()

    def do_POST(self):
        parts = self.parts()
        if parts == ["volumes", "create"]:
            super().do_POST()
            return
        if parts == ["containers", "create"]:
            job = json.loads(self.read_body())
            phase = job["Labels"].get("logos.agent.helper", "agent")
            assert phase in ("prepare", "agent") and phase not in self.server.created
            assert job["Image"] == FIXED_IMAGE and job["User"] == "agent" and job["WorkingDir"] == "/workspace"
            assert job["Labels"]["logos.agent.managed"] == "true" and job["Labels"]["logos.agent.session"] == "1"
            config = job["HostConfig"]
            assert config["ReadonlyRootfs"] and config["CapDrop"] == ["ALL"]
            assert config["SecurityOpt"] == ["no-new-privileges:true"] and config["Memory"] == 128 << 20
            binds = ["logos_agent_ws_test:/workspace", str(ART / "1") + ":/artifacts"]
            if phase == "agent":
                binds.append(str(STATE / "1") + ":/logos/state:ro")
            assert config["Binds"] == binds
            child = Child(phase, job)
            assert child.env["LOGOS_SESSION_PHASE"] == phase
            assert not any(
                key in child.env for key in ("GITHUB_TOKEN", "GH_TOKEN", "HTTP_PROXY", "HTTPS_PROXY", "GIT_SSH_COMMAND")
            )
            if phase == "prepare":
                assert config["NetworkMode"] == "none" and child.env["LOGOS_SESSION_NO_CHECKOUT"] == "1"
                assert not child.env["LOGOS_REPO_URL"] and not child.env["LOGOS_REPO_SLUG"]
            else:
                assert config["NetworkMode"] == "logos-agent-net" and child.env["ANTHROPIC_MODEL"] == "offline"
            cid = str(uuid.uuid4())
            self.server.created[phase] = cid
            self.server.children[cid] = child
            self.respond({"Id": cid}, 201)
        elif len(parts) == 3 and parts[0] == "containers" and parts[2] == "start" and parts[1] in self.server.children:
            self.server.children[parts[1]].start()
            self.respond({})
        else:
            self.respond({}, 404)

    def do_DELETE(self):
        parts = self.parts()
        if len(parts) != 2 or parts[0] != "containers" or parts[1] not in self.server.children:
            self.respond({}, 404)
            return
        child = self.server.children[parts[1]]
        assert child.state() == ("exited", 0), (child.phase, child.state(), pathlib.Path(child.log.name).read_text())
        self.server.children.pop(parts[1])
        child.log.close()
        self.respond({})


def main():
    global WORKER, WORKSPACE
    if len(sys.argv) > 1:
        WORKER, WORKSPACE = sys.argv[1:]
    ROOT.mkdir(mode=0o700)
    assert os.geteuid() == 10001 and MODEL.parent.is_mount() and CHECKOUT.is_mount()
    assert not pathlib.Path("/var/run/docker.sock").exists()
    (CHECKOUT / ".home").mkdir()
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
    MODEL.write_text(
        '#!/bin/sh\nset -eu\ntest -z "${GITHUB_TOKEN:-}"\n'
        'printf "called\\n" >> "$LOGOS_ARTIFACT_DIR/executions"\n'
        'while ! test -e "$LOGOS_ARTIFACT_DIR/release"; do sleep 0.1; done\n'
        """printf '%s' '{"packages":["offline-fixture"]}' > "$LOGOS_ARTIFACT_DIR/fleet-assessment.json"\n"""
        """printf '%s\\n' '{"type":"result","subtype":"success","usage":{"input_tokens":3,"output_tokens":1}}'\n"""
    )
    MODEL.chmod(0o755)
    (ROOT / "token").write_text(KEY)
    with Daemon(str(ROOT / "engine.sock"), ReleaseEngine) as engine, CoreServer(("127.0.0.1", 0), ReleaseCore) as core:
        engine.children, engine.created = {}, {}
        engine.volumes = {
            name: {"Name": name, "Mountpoint": str(path)}
            for name, path in (
                ("logos_agent_artifacts", ART),
                ("logos_agent_state", STATE),
                ("logos_agent_ws_test", CHECKOUT),
            )
        }
        core.lock = threading.Lock()
        core.evidence_request, core.received_evidence = None, False
        core.owners, core.unexpected = set(), set()
        core.transitions, core.heartbeats = [], []
        core.row = {
            "id": 1,
            "workspace_id": 1,
            "status": "starting",
            "no_push": True,
            "open_pull_request": False,
            "trigger_kind": "security-fleet",
            "trigger_ref": "security-fleet:1:1",
            "model": "offline",
            "memory_mb": 128,
            "task": "Summarize the supplied package inventory.",
        }
        tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        tls.load_cert_chain(cert, key)
        core.socket = tls.wrap_socket(core.socket, server_side=True)
        serve(engine)
        serve(core)
        env = {
            **os.environ,
            "LOGOS_AGENT_CORE_URL": f"https://127.0.0.1:{core.server_port}/api/agent",
            "LOGOS_AGENT_DOCKER_SOCKET": str(ROOT / "engine.sock"),
            "LOGOS_AGENT_WORKER_KEY_FILE": str(ROOT / "token"),
            "LOGOS_AGENT_IDENTITY_DIR": str(ROOT / "identity"),
            "LOGOS_AGENT_ARTIFACT_ROOT": str(ART),
            "LOGOS_AGENT_STATE_ROOT": str(STATE),
            "LOGOS_AGENT_WORKSPACE_IMAGE": FIXED_IMAGE,
            "SSL_CERT_FILE": str(cert),
            "LOGOS_AGENT_WORKER_ID": "fixture",
            "LOGOS_AGENT_ENVIRONMENT": "replay",
            "LOGOS_AGENT_DEFAULT_MODEL": "offline",
        }
        with (ROOT / "worker.log").open("w") as logs:

            def start():
                return subprocess.Popen([WORKER], env=env, stdout=logs, stderr=subprocess.STDOUT)

            first = start()
            wait_for(lambda: core.row["status"] == "running" and (ART / "1/executions").exists(), [first], logs)
            cid = core.row["container_id"]
            agent = engine.children[cid].proc
            first.kill()
            first.wait(5)
            assert agent.poll() is None
            core.heartbeats.clear()
            second = start()
            try:
                wait_for(lambda: True in core.heartbeats, [second, agent], logs)
                assert engine.children[cid].proc.pid == agent.pid
                (ART / "1/release").touch()
                wait_for(lambda: core.received_evidence and not engine.children, [second], logs)
                second.send_signal(signal.SIGTERM)
                assert second.wait(10) == 0 and not core.heartbeats[-1]
            finally:
                if second.poll() is None:
                    second.kill()
                    second.wait()
        assert len(core.owners) == 1 and not core.unexpected, core.unexpected
        assert core.transitions == ["running", "finalizing", "succeeded"]
        assert list(engine.created) == ["prepare", "agent"] and cid == engine.created["agent"]
        assert (ART / "1/executions").read_text() == "called\n"
        assert (STATE / "1/active-origin").read_text() == "1767225601.750000"
        assert core.row["tokens_in"] == 3 and core.row["tokens_out"] == 1
        assert len(json.loads((STATE / "1/checkout_baseline.json").read_text())["checkout_sha"]) == 40
        print(
            json.dumps(
                {
                    "profile": "offline-inventory",
                    "workspace_starts": 1,
                    "worker_starts": 2,
                    "same_live_process": True,
                    "same_installation": True,
                    "transitions": core.transitions,
                    "tokens_in": 3,
                    "tokens_out": 1,
                    "remaining_children": 0,
                    "evidence_read_with_checkout_proof": True,
                }
            )
        )


if __name__ == "__main__":
    main()
