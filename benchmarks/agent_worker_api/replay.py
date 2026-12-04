"""Replay authenticated worker operations against the real API, Postgres and Unix socket hops."""

import asyncio
import concurrent.futures
import hashlib
import http.client
import ipaddress
import json
import math
import os
import socketserver
import sys
import threading
import time
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

WORKER_KEY = "test-worker-key-with-32-characters"
SESSION_GRANT = "Bearer " + "_" * 43
BODY = b'{"stream":true}'
REPLY = b"data: first\n\ndata: [DONE]\n\n"
ADDRESS = "172.20.0.3"
EXPECTED_TAG = str(
    ipaddress.IPv6Address(hashlib.sha256(b"worker\0" + ipaddress.ip_address(ADDRESS).packed).digest()[:16])
)
HEADERS = {
    "Authorization": "Bearer " + WORKER_KEY,
    "X-Logos-Environment": "test",
    "X-Logos-Worker": "worker",
    "X-Logos-Installation": "11111111-2222-4333-8444-555555555555",
    "X-Logos-Worker-Address": ADDRESS,
    "X-Logos-Session-Grant": SESSION_GRANT,
    "Content-Type": "application/json",
}


class Fixture(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def do_POST(self):
        body = self.read_body()
        cloud = "cloud" in self.server.server_address
        if (
            self.path != "/v1/messages?param=1&param=2"
            or self.headers.get("X-Logos-Worker-Address") != EXPECTED_TAG
            or self.headers.get("X-Logos-Worker-Proof") != "Bearer fixture-core-secret"
            or self.headers.get("Authorization") != (SESSION_GRANT if cloud else None)
            or self.headers.get("X-Logos-Session-Grant") is not None
            or body != BODY
        ):
            self.send_error(400)
            return
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Content-Length", str(len(REPLY)))
        self.send_header("Request-Id", "fixture")
        self.send_header("Authorization", "private")
        self.end_headers()
        self.wfile.write(REPLY)

    def read_body(self):
        if self.headers.get("Transfer-Encoding") != "chunked":
            return self.rfile.read(int(self.headers["Content-Length"]))
        data = bytearray()
        while True:
            length = int(self.rfile.readline().strip(), 16)
            if not length:
                self.rfile.readline()
                return bytes(data)
            data.extend(self.rfile.read(length))
            self.rfile.readline()

    def log_message(self, *_):
        pass


class ModelSocket(socketserver.ThreadingUnixStreamServer):
    daemon_threads = True
    request_queue_size = 128


def operator_identity():
    import jwt
    from cryptography.hazmat.primitives.asymmetric import rsa

    key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    public = json.loads(jwt.algorithms.RSAAlgorithm.to_jwk(key.public_key()))
    public.update(kid="replay", alg="RS256", use="sig")
    bundle = json.dumps({"keys": [public]}).encode()
    claims = {
        "sub": "25d630b4-32ba-4668-93fd-d14b1c9a76b5",
        "aud": "replay",
        "iss": "https://issuer.example.invalid",
        "exp": int(time.time()) + 3600,
    }
    Path("/identity/operator").write_text(jwt.encode(claims, key, algorithm="RS256", headers={"kid": "replay"}))

    class SigningKeys(BaseHTTPRequestHandler):
        # Match the asyncio TCP transport used by the orchestrator HTTP server.
        disable_nagle_algorithm = os.environ.get("FIXTURE_TCP_NODELAY", "1") == "1"
        protocol_version = "HTTP/1.1"

        def do_GET(self):
            if self.path == "/jwks":
                data = bundle
            elif (
                self.path == "/logosdb/scheduler_state"
                and self.headers.get("Authorization") == "Bearer fixture-core-secret"
            ):
                data = json.dumps(
                    {
                        "logosnode": {
                            "providers": {
                                "1": {
                                    "runtime": {
                                        "online": True,
                                        "session_id": "benchmark",
                                        "observed_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
                                    },
                                    "models": {
                                        "7": {
                                            "model_name": "local-model",
                                            "loaded": True,
                                            "active": 4,
                                            "active_by_api_key": {"42": 1},
                                            "admission": {"can_admit": True, "batch_limit": 2},
                                            "engine_lanes": [
                                                {"runtime_state": "running", "requests_running": 4, "queue_waiting": 0}
                                            ],
                                        }
                                    },
                                }
                            }
                        }
                    }
                ).encode()
            else:
                self.send_error(404)
                return
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def log_message(self, *_):
            pass

    server = ThreadingHTTPServer(("127.0.0.1", 8900), SigningKeys)
    threading.Thread(target=server.serve_forever).start()


def fixture():
    operator_identity()
    Path("/identity/agent_worker_keys").write_text(
        json.dumps({"worker": hashlib.sha256(WORKER_KEY.encode()).hexdigest()})
    )
    for mode in ("local", "cloud"):
        path = Path(f"/run/logos-agent-{mode}/gateway.sock")
        path.unlink(missing_ok=True)
        server = ModelSocket(str(path), Fixture)
        os.chmod(path, 0o666)
        threading.Thread(target=server.serve_forever).start()


def replay(scenario, count):
    timings = []
    connection = http.client.HTTPConnection("127.0.0.1", 8082, timeout=15)
    operator = (
        Path("/identity/operator").read_text()
        if scenario in ("events", "sessions", "capacity", "controls", "triggers")
        else None
    )
    try:
        for _ in range(count):
            start = time.perf_counter_ns()
            method, headers = "POST", HEADERS
            if scenario == "write_replay":
                route = "/worker/v1/store/record_reply_attempt"
                body = json.dumps(
                    {
                        "session_id": 1,
                        "delivered": False,
                        "_request_id": str(uuid.uuid4()),
                        "_issued_at": int(time.time()),
                    }
                ).encode()
            elif scenario in ("capacity", "controls", "triggers"):
                method, headers = "GET", {"Authorization": f"Bearer {operator}"}
                route, body = "/" + scenario, None
            elif scenario == "sessions":
                method, headers = "GET", {"Authorization": f"Bearer {operator}"}
                route, body = "/sessions?status=running&limit=10", None
            elif scenario == "events":
                method, headers = "GET", {"Authorization": f"Bearer {operator}"}
                route, body = "/sessions/1/events?after_id=8&limit=5", None
            elif scenario == "heartbeat":
                route, body = (
                    "/worker/v1/heartbeat",
                    b'{"ready":true,"resources":{"max_parallel":4,"session_memory_mb":512,"budget_mb":4096}}',
                )
            elif scenario == "grant":
                route, body = "/worker/v1/store/egress_grant", b'{"session_id":1}'
            else:
                route, body = f"/worker/v1/model/{scenario}/v1/messages?param=1&param=2", BODY
            connection.request(method, route, body, headers)
            response = connection.getresponse()
            payload = response.read()
            if scenario == "write_replay":
                if response.status != 200 or json.loads(payload) is not None:
                    raise RuntimeError(f"Fresh write failed: {response.status} {payload[:300]}")
                connection.request(method, route, body, headers)
                response = connection.getresponse()
                payload = response.read()
            elapsed = (time.perf_counter_ns() - start) / 1e6
            if response.status != 200:
                raise RuntimeError(f"{scenario}: HTTP {response.status}: {payload[:300]}")
            if scenario == "write_replay":
                assert json.loads(payload) is None
            elif scenario == "triggers":
                data = json.loads(payload)
                assert data["enabled"] and not data["polling"] and data["account"] == "LogosOSSAgent", data
                assert (data["active_sessions"], data["max_active_sessions"], data["queued_total"]) == (0, 10, 0), data
            elif scenario == "capacity":
                data = json.loads(payload)
                assert data["models_local_only"] and data["may_start"] and data["remote_may_start"], data
                assert (data["busy_slots"], data["total_slots"], data["own_slots"], data["other_slots"]) == (
                    4,
                    6,
                    1,
                    3,
                ), data
            elif scenario == "controls":
                data = json.loads(payload)
                assert data["mode"] == "running" and data["admits_new_sessions"], data
                assert (data["max_parallel"], data["session_memory_mb"], data["memory_reserved_mb"]) == (
                    4,
                    512,
                    512,
                ), data
            elif scenario == "sessions":
                rows = json.loads(payload)
                assert len(rows) == 1 and rows[0]["id"] == 1 and rows[0]["workspace_name"] == "test workspace"
                assert rows[0]["paused_seconds"] == 0 and rows[0]["memory_current_bytes"] is None
            elif scenario == "events":
                events = json.loads(payload)
                assert [e["id"] for e in events] == list(range(9, 14))
                assert all(
                    e["session_id"] == 1 and e["kind"] == "log" and e["payload"] == {"line": f"fixture {e['id']}"}
                    for e in events
                )
            elif scenario == "heartbeat":
                data = json.loads(payload)
                assert data["commands"] == [] and data["last_contact"]
            elif scenario == "grant":
                assert json.loads(payload) == {
                    "status": "running",
                    "token_hash": "a" * 64,
                    "hosts": ["example.invalid"],
                    "unrestricted": False,
                }
            else:
                assert payload == REPLY and response.getheader("Request-Id") == "fixture"
                assert response.getheader("Authorization") is None
            timings.append(elapsed)
    finally:
        connection.close()
    return timings


async def durable_writes():
    import asyncpg

    db = await asyncpg.connect("postgresql://postgres:fixture@127.0.0.1/postgres")
    try:
        return await db.fetchval("SELECT reply_attempts FROM agent_sessions WHERE id=1")
    finally:
        await db.close()


def measure():
    for _ in range(120):
        try:
            connection = http.client.HTTPConnection("127.0.0.1", 8082, timeout=1)
            connection.request("GET", "/health")
            health = json.loads(connection.getresponse().read())
            connection.close()
            if health["database"]:
                break
        except (OSError, ValueError):
            pass
        time.sleep(0.25)
    else:
        raise RuntimeError("API did not become ready")
    per_client = int(os.environ.get("PER_CLIENT", "64"))
    for scenario in sys.argv[2:] or ("grant", "local", "cloud"):
        if scenario in ("capacity", "controls"):
            replay("heartbeat", 1)
        if scenario == "capacity":
            # The Python service fills its last known model policy on the first observation.
            token = Path("/identity/operator").read_text()
            connection = http.client.HTTPConnection("127.0.0.1", 8082, timeout=15)
            connection.request("GET", "/capacity", headers={"Authorization": f"Bearer {token}"})
            response = connection.getresponse()
            response.read()
            connection.close()
            assert response.status == 200
        before = asyncio.run(durable_writes()) if scenario == "write_replay" else None
        with concurrent.futures.ThreadPoolExecutor(max_workers=8) as pool:
            list(pool.map(lambda _: replay(scenario, 2), range(8)))
            start = time.monotonic()
            samples = sorted(t for batch in pool.map(lambda _: replay(scenario, per_client), range(8)) for t in batch)
            elapsed = time.monotonic() - start
        if before is not None and asyncio.run(durable_writes()) - before != len(samples) + 16:
            raise RuntimeError("The number of committed writes does not match the number of unique request IDs")
        print(
            json.dumps(
                {
                    "scenario": scenario,
                    "requests": len(samples),
                    "concurrency": 8,
                    "rps": round(len(samples) / elapsed, 2),
                    **{f"p{q}_ms": round(samples[math.ceil(q * len(samples) / 100) - 1], 3) for q in (50, 95, 99)},
                }
            ),
            flush=True,
        )


if __name__ == "__main__":
    {"fixture": fixture, "measure": measure}[sys.argv[1]]()
