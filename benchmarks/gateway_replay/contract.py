"""Compare Java and Go through their public HTTP interfaces and persisted billing rows.

With GATEWAY_REPLAY_BIN, GATEWAY_REPLAY_WAR and GATEWAY_REPLAY_JRE set as for
measure.py, run "python3 contract.py run --out contract.json". The contract
owns a new Compose project, network namespace and DB volume. No ports are
published to the host. Only one gateway runs at a time.
"""

import argparse
import contextlib
import hashlib
import http.client
import json
import os
import socket
import struct
import subprocess
import tempfile
import time
import uuid
from dataclasses import dataclass, field
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from threading import Event

import native_contract

ROOT = Path(__file__).resolve().parent
PUBLIC_KEY = "lg-bench-gw-0000"
CLOUD_TOKEN = "bench-upstream-key"
MODEL = "bench-cloud-model"
LOCAL = "bench-local-model"
ALIAS = "contract-cloud-alias"
AUDIO = bytes(range(256)) * 4
BOUNDARY = "logos-contract"
MULTIPART = (
    b'--logos-contract\r\nContent-Disposition: form-data; name="file"; filename="sample.bin"\r\n'
    b"Content-Type: application/octet-stream\r\n\r\n\x00\xff\x01\x10\r\n--logos-contract--\r\n"
)
RAW_USAGE = {"prompt_tokens": 100, "completion_tokens": 12, "total_tokens": 112}
CACHED_USAGE = dict(RAW_USAGE, prompt_tokens_details={"cached_tokens": 30})
CACHED_COST = 70 * 20 + 30 * 5 + 12 * 120
STANDARD_COST = 100 * 20 + 12 * 120


def encoded(value):
    return json.dumps(value, separators=(",", ":"), ensure_ascii=False).encode()


class Provider(BaseHTTPRequestHandler):
    """One deterministic endpoint doubles as the provider and orchestrator."""

    protocol_version = "HTTP/1.1"
    release = Event()

    def log_message(self, fmt, *args):
        pass

    def reply(self):
        if self.path == "/contract-release":
            self.release.set()
            self.send_response(204)
            self.end_headers()
            return
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        payload = json.loads(body) if body and "json" in self.headers.get("Content-Type", "") else {}
        if native_contract.provider(self, body, payload):
            return
        azure = self.headers.get("api-key") == "synthetic-azure-model-key"
        cloud = azure or self.headers.get("Authorization") == "Bearer " + CLOUD_TOKEN
        mode = payload.get("contract", "ordinary") if isinstance(payload, dict) else "ordinary"
        usage = CACHED_USAGE if mode in ("cached", "fail", "stream", "stream-error", "disconnect") else RAW_USAGE
        if mode in ("zero", "stream-zero"):
            usage = {"prompt_tokens": 0, "completion_tokens": 0}
        elif mode == "partial-zero":
            usage = {"prompt_tokens": 0, "provider_delivered_nothing": 1, "usage_estimated": 1}
        meta = {
            "route": "cloud" if cloud else "orchestrator",
            "method": self.command,
            "azure_model_auth": azure,
            "image_deployment": self.headers.get("x-ms-oai-image-generation-deployment"),
            "target": self.path,
            "model": payload.get("model") if isinstance(payload, dict) else None,
            "consumer_header": self.headers.get("X-Consumer-Marker"),
            "hop": self.headers.get("X-Drop"),
            "content_type": self.headers.get("Content-Type"),
            "included_usage": payload.get("stream_options", {}).get("include_usage"),
            "raw_sha256": hashlib.sha256(body).hexdigest() if not cloud else None,
        }
        if payload.get("contract") == "handoff":
            meta["local_selection"] = self.headers.get("X-Logos-Gateway-Local-Deployment")
        content_type = "application/json"
        status = 200
        if not cloud:
            output = encoded(meta)
        elif mode == "audio":
            content_type, output = "audio/mpeg", AUDIO
        elif mode == "large":
            output = encoded({"padding": "z" * (1 << 20), "usage": usage})
        elif mode == "fail":
            status, output = 429, encoded({"error": {"message": "synthetic throttle"}, "usage": usage})
        elif mode == "disconnect":
            self.release.clear()
            content_type = "text/event-stream"
            first = b'data: {"choices":[{"delta":{"content":"first"}}]}\n\n'
            remaining = b": " + b"." * (64 << 10) + b"\n\n"
            remaining += b"data: " + encoded({"response": {"usage": usage}, "type": "response.completed"}) + b"\n\n"
            output = first + remaining + b"data: [DONE]\n\n"
        elif mode in ("stream", "stream-error", "stream-zero"):
            content_type = "text/event-stream"
            chunks = [{"choices": [{"delta": {"role": "assistant"}}]}, {"choices": [{"delta": {"content": "ö"}}]}]
            if mode == "stream-error":
                chunks.append(
                    {"type": "response.failed", "response": {"error": {"message": "synthetic fail"}, "usage": usage}}
                )
            else:
                chunks.append({"type": "response.completed", "response": {"usage": usage}, "provider": meta})
            output = b"".join(b"data: " + encoded(chunk) + b"\n\n" for chunk in chunks) + b"data: [DONE]\n\n"
        else:
            output = encoded({"provider": meta, "usage": usage, "service_tier": "default"})
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(output)))
        self.send_header("X-Contract", "preserved")
        self.send_header("Connection", "X-Private-Hop")
        self.send_header("X-Private-Hop", "drop-this")
        self.send_header("X-Logos-Agent-Token", "drop-this")
        if status == 429:
            self.send_header("Retry-After", "17")
        self.end_headers()
        if mode == "disconnect" and cloud:
            self.wfile.write(first)
            self.wfile.flush()
            if not self.release.wait(10):
                raise RuntimeError("client failed to release the synthetic provider")
            self.wfile.write(output[len(first) :])
        elif self.command != "HEAD":
            self.wfile.write(output)

    do_POST = do_GET = do_PUT = do_DELETE = reply


@dataclass
class Case:
    name: str
    path: str = "/v1/chat/completions"
    payload: object = None
    method: str = "POST"
    status: int = 200
    route: str = "cloud"
    headers: dict = field(default_factory=dict)
    key: str = PUBLIC_KEY
    ledger: str | None = "success"
    cost: int | None = STANDARD_COST
    full: bool = False
    billing_issue: str | None = None


def cases():
    def chat(**kwargs):
        return dict(model=MODEL, messages=[{"role": "user", "content": "synthetic input"}], **kwargs)

    deny = {"route": "", "ledger": None}
    proxy = {"route": "orchestrator", "ledger": None}
    return [
        Case(
            "full-cached",
            payload=chat(contract="cached", reasoning_effort="high"),
            headers={"logos-logging": "yes"},
            full=True,
            cost=CACHED_COST,
        ),
        Case("custom-cloud", payload=chat(), key="lg-contract-granted", full=True),
        Case("opt-out", payload=chat(), key="lg-contract-granted", headers={"logos-logging": "no"}),
        Case("no-team-grants", payload=chat(), key="lg-contract-inherited", status=404, **deny),
        Case("billing-uncached", "/openai/completions?one=a&one=b", {"model": MODEL, "prompt": "hello"}),
        Case("measured-zero", payload=chat(contract="zero"), cost=0),
        Case("sse-measured-zero", payload=chat(stream=True, contract="stream-zero"), cost=0),
        Case(
            "partial-zero", payload=chat(contract="partial-zero"), cost=1000000, billing_issue="fallback_missing_usage"
        ),
        *[
            Case(
                operation,
                "/v1/" + operation,
                {"model": MODEL, "input": "synthetic"},
                cost=1000000 if operation.startswith("images/") else STANDARD_COST,
                billing_issue="fallback_missing_price" if operation.startswith("images/") else None,
            )
            for operation in (
                "embeddings",
                "images/generations",
                "images/edits",
                "images/variations",
                "audio/transcriptions",
                "audio/translations",
            )
        ],
        Case(
            "azure-image-tool",
            "/v1/responses?api-version=chosen&part=one&part=two",
            {"model": "contract-azure-chat", "tools": [{"type": "image_generation", "model": "contract-image"}]},
        ),
        Case("native-dialect", payload={**chat(), "model": "contract-native-messages"}, **proxy),
        Case("alias", payload={**chat(), "model": ALIAS}),
        Case("replica", payload={**chat(), "model": "planner-" + MODEL + "-2"}),
        Case("permitted-local", payload={**chat(), "model": LOCAL}, **proxy),
        Case("custom-local", payload={**chat(), "model": LOCAL}, key="lg-contract-custom", **proxy),
        Case("policy", payload=chat(), headers={"policy": "test-policy"}, **proxy),
        Case("reuse-context", payload=chat(), headers={"logos-context": "test-context"}, **proxy),
        Case("resource-mode", payload={"messages": []}, **proxy),
        Case("messages", "/v1/messages", chat(), **proxy),
        Case("listing", "/openai/models?limit=3", method="GET", **proxy),
        Case("job", "/jobs/contract?group=A&group=B", method="GET", **proxy),
        Case(
            "multipart",
            "/v1/files",
            MULTIPART,
            headers={"Content-Type": "multipart/form-data; boundary=" + BOUNDARY},
            **proxy,
        ),
        Case("private-provider", payload=chat(), status=404, key="lg-contract-local", **deny),
        Case("invalid-key", payload=chat(), status=401, key="invalid-contract", **deny),
        Case("unknown-model", payload={"model": "missing-contract-model"}, status=404, **deny),
        Case("stored-response", "/v1/responses", {"model": MODEL, "previous_response_id": "ref"}, status=400, **deny),
        Case(
            "stored-item",
            "/v1/responses",
            {"model": MODEL, "input": [{"type": "item_reference", "id": "ref"}]},
            status=400,
            **deny,
        ),
        Case(
            "image-permission",
            "/v1/responses",
            {"model": MODEL, "tools": [{"type": "image_generation", "model": "ungranted-image-model"}]},
            status=403,
            route="",
            ledger="error",
            cost=0,
        ),
        Case(
            "cloud-error",
            payload=chat(contract="fail"),
            status=429,
            ledger="error",
            headers={"logos-logging": "FULL"},
            full=True,
            cost=CACHED_COST,
        ),
        Case(
            "sse",
            payload=chat(stream=True, contract="stream"),
            headers={"logos_logging": "FULL"},
            full=True,
            cost=CACHED_COST,
        ),
        Case(
            "sse-provider-error",
            "/v1/responses",
            {"model": MODEL, "stream": True, "contract": "stream-error"},
            ledger="error",
            cost=CACHED_COST,
        ),
        Case(
            "speech",
            "/v1/audio/speech",
            {"model": MODEL, "contract": "audio"},
            headers={"logos-logging": "FULL"},
            full=True,
            cost=1000000,
            billing_issue="fallback_missing_usage",
        ),
        Case(
            "large-json",
            "/v1/responses",
            {"model": MODEL, "contract": "large"},
            headers={"logos-logging": "FULL"},
            full=True,
        ),
        Case("disconnect", payload=chat(stream=True, contract="disconnect"), cost=CACHED_COST),
        Case("cap-status", "/internal/provider-spend/status", method="GET", key="evaluation-only", **deny),
        Case("cap-status-unauthorized", "/internal/provider-spend/status", method="GET", status=401, **deny),
        Case("provider-cap", payload={"model": "contract-capped-model"}, status=402, route="", ledger="error", cost=0),
        Case("budget", payload=chat(), status=402, key="lg-bench-gw-budget-0000", route="", ledger="error", cost=0),
        Case("rpm", payload=chat(), status=429, key="lg-bench-gw-budget-0000", route="", ledger="error", cost=0),
    ]


def call(port, case):
    headers = {
        "Authorization": "Bearer " + case.key,
        "X-Consumer-Marker": "present",
        "Connection": "X-Drop",
        "X-Drop": "secret",
    }
    if isinstance(case.payload, bytes):
        body = case.payload
    elif case.payload is not None:
        body = encoded(case.payload)
        headers["Content-Type"] = "application/json"
    else:
        body = b""
    headers.update(case.headers)
    with contextlib.closing(http.client.HTTPConnection("127.0.0.1", port, timeout=20)) as conn:
        conn.request(case.method, case.path, body, headers)
        response = conn.getresponse()
        if case.name == "disconnect":
            assert response.status == 200 and response.readline().startswith(b"data: "), case.name
            assert response.readline().strip() == b"", case.name
            # Close the downstream socket before the provider sends its usage frame.
            conn.sock.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
            response.close()
            conn.close()
            with contextlib.closing(http.client.HTTPConnection("127.0.0.1", 29100, timeout=5)) as control:
                control.request("POST", "/contract-release", b"")
                assert control.getresponse().status == 204
            return {"status": 200, "partial_stream": True}
        raw = response.read()
        if response.status != case.status:
            raise AssertionError(f"{case.name}: expected {case.status}, got {response.status}: {raw[:280]!r}")
        content_type = response.getheader("Content-Type", "")
        selected_headers = {
            h: response.getheader(h) for h in ("X-Contract", "X-Private-Hop", "X-Logos-Agent-Token", "Retry-After")
        }
        if "text/event-stream" in content_type:
            values = [line[6:] for line in raw.splitlines() if line.startswith(b"data: ")]
            assert values[-1] == b"[DONE]", case.name
            reply = [json.loads(v) for v in values[:-1]]
            meta = reply[-1].get("provider")
            returned_usage = reply[-1]["response"]["usage"]
        elif case.name in ("speech", "large-json"):
            reply = hashlib.sha256(raw).hexdigest()
            expected = AUDIO if case.name == "speech" else encoded({"padding": "z" * (1 << 20), "usage": RAW_USAGE})
            assert hashlib.sha256(expected).hexdigest() == reply, case.name
            meta, returned_usage = None, None
        else:
            reply = json.loads(raw)
            meta = reply if case.route == "orchestrator" else reply.get("provider")
            returned_usage = reply.get("usage")
        if case.name == "cap-status":
            assert reply["blocked_provider_ids"] == [654] and 1 <= reply["valid_for_ms"] <= 5000, reply
            # Compare the snapshot contents. The lease ages between refresh and each request.
            reply["valid_for_ms"] = "1..5000"
        if case.route:
            media_type = content_type.partition(";")[0].lower()
            expected_type = {
                "speech": "audio/mpeg",
                "sse": "text/event-stream",
                "sse-measured-zero": "text/event-stream",
                "sse-provider-error": "text/event-stream",
            }
            assert media_type == expected_type.get(case.name, "application/json"), (case.name, media_type)
            selected_headers["media_type"] = media_type
            if case.name == "cloud-error":
                assert selected_headers["Retry-After"] == "17", selected_headers
            assert selected_headers["X-Contract"] == "preserved", case.name
            assert not selected_headers["X-Private-Hop"] and not selected_headers["X-Logos-Agent-Token"], case.name
        if meta:
            target = case.path
            if case.route == "cloud" and target.startswith("/openai/"):
                target = "/v1/" + target.removeprefix("/openai/")
            model = case.payload.get("model") if isinstance(case.payload, dict) else None
            if case.name == "azure-image-tool":
                target = "/openai/responses?api-version=chosen&part=one&part=two"
                model = "chat-unit"
                assert meta["azure_model_auth"] and meta["image_deployment"] == "image-unit", meta
            assert meta["target"] == target and meta["model"] == model, (case.name, meta)
            assert meta["route"] == case.route and meta["hop"] is None and meta["method"] == case.method, (
                case.name,
                meta,
            )
            assert meta["consumer_header"] == ("present" if case.route == "orchestrator" else None), (case.name, meta)
            if case.route == "orchestrator":
                assert meta["raw_sha256"] == hashlib.sha256(body).hexdigest(), (case.name, meta)
            if case.name == "sse":
                assert meta["included_usage"] is True, meta
        if returned_usage and (case.cost is None or case.billing_issue is not None):
            assert "cost" not in returned_usage and "cost_currency" not in returned_usage, (case.name, returned_usage)
        elif returned_usage:
            assert returned_usage["cost_currency"] == "USD" and round(returned_usage["cost"] * 1e8) == case.cost, (
                case.name,
                returned_usage,
            )
        return {"status": response.status, "body": reply, "headers": selected_headers}


def shared_cases(legacy):
    if legacy:
        return cases()
    # The Go gateway now owns these operations locally and canonicalizes cloud aliases.
    moved = {"alias", "replica", "policy", "reuse-context", "messages", "native-dialect", "listing", "job", "multipart"}
    return [c for c in cases() if c.name not in moved]


def probe(port, legacy):
    responses = {}
    for case in shared_cases(legacy):
        responses[case.name] = call(port, case)
    return responses


LEDGER_QUERY = """
SELECT coalesce(json_agg(items ORDER BY id),'[]') FROM (
 SELECT id, result_status::text AS status, privacy_level::text AS level, reasoning_effort AS reasoning, input_payload,
 response_payload, error_message, rate_limit_admitted, service_tier, api_key_id AS key, provider_id AS provider,
 classification_statistics #>> '{billing,issue}' AS billing_issue,
 model_id AS model, cost_finalized AS finalized,
 settled_cost_micro_cents AS cost, timestamp_response>=timestamp_request AS finished,
 CASE WHEN timestamp_provider_call IS NULL THEN NULL ELSE timestamp_forwarding<=timestamp_provider_call
    AND timestamp_provider_call<=time_at_first_token AND time_at_first_token<=timestamp_provider_response
    AND timestamp_provider_response<=timestamp_response END AS ordered,
 (SELECT jsonb_object_agg(tt.name,ut.token_count) FROM usage_tokens ut JOIN token_types tt ON tt.id=ut.type_id
  WHERE ut.log_entry_id=l.id) AS usage
 FROM log_entry l WHERE id>%d
) items
"""


def verify_ledger(rows, responses, legacy, *, java=False):
    expected = [case for case in shared_cases(legacy) if case.ledger]
    if len(rows) != len(expected):
        raise AssertionError(f"expected {len(expected)} ledger entries, observed {len(rows)}")
    for row, case in zip(rows, expected):
        row.pop("id")
        if case.name == "large-json":
            # Only the current Go gateway reads usage beyond the payload retention limit.
            if java or legacy:
                case.cost = 1000000
                case.billing_issue = "fallback_missing_usage"
                assert row["usage"] is None, (case.name, row)
            else:
                assert row["usage"] == RAW_USAGE, (case.name, row)
        assert row["status"] == case.ledger and row["finalized"] and row["finished"] and row["cost"] == case.cost, (
            case.name,
            row,
        )
        assert bool(row["error_message"]) == (case.ledger == "error"), (case.name, row)
        assert row["billing_issue"] == case.billing_issue, (case.name, row)
        assert row["rate_limit_admitted"] is (False if case.name == "rpm" else None), (case.name, row)
        assert row["level"] == ("FULL" if case.full else "BILLING"), (case.name, row)
        assert row["input_payload"] == (case.payload if case.full else None), (case.name, row)
        assert row["ordered"] is (True if case.route == "cloud" else None), (case.name, row)
        expected_key = {"lg-contract-granted": 653, "lg-bench-gw-budget-0000": 502}.get(case.key, 501)
        expected_deployment = {"provider-cap": 654, "azure-image-tool": 656}.get(case.name, 501)
        assert (row["key"], row["model"], row["provider"]) == (
            expected_key,
            expected_deployment,
            expected_deployment,
        ), (case.name, row)
        if case.name in ("full-cached", "cloud-error", "custom-cloud"):
            assert row["response_payload"] == responses[case.name]["body"], (case.name, row)
            assert round(row["response_payload"]["usage"]["cost"] * 1e8) == case.cost, (case.name, row)
        else:
            assert row["response_payload"] is None, (case.name, row)
        if case.cost in (STANDARD_COST, CACHED_COST):
            assert row["usage"]["prompt_tokens"] == 100 and row["usage"]["completion_tokens"] == 12, (case.name, row)
            assert row["usage"].get("prompt_cached_tokens", 0) == (30 if case.cost == CACHED_COST else 0), (
                case.name,
                row,
            )
        if case.name == "full-cached":
            assert row["reasoning"] == "high", row
    return dict(zip((c.name for c in expected), rows))


def run(out, legacy):
    if out.exists():
        raise FileExistsError(out)
    project = f"logos-gateway-contract-{uuid.uuid4().hex[:10]}"
    command = ["docker", "compose", "-p", project, "-f", str(ROOT / "compose.yaml")]
    config = json.loads(subprocess.check_output([*command, "config", "--format", "json"], text=True))
    # A separate project avoids changing a benchmark's upstream, fixtures or published database port.
    config["services"]["client"].pop("ports", None)
    config["services"]["upstream"].update(
        image="python:3.13-slim",
        command=["python", "/bench/contract.py", "serve"],
        volumes=[{"type": "bind", "source": str(ROOT), "target": "/bench", "read_only": True}],
    )
    binary = Path(os.environ["GATEWAY_REPLAY_BIN"]) / os.environ.get("GATEWAY_REPLAY_BINARY", "gateway")
    war = Path(os.environ["GATEWAY_REPLAY_WAR"])
    if not war.is_file() or not binary.is_file():
        raise FileNotFoundError("set GATEWAY_REPLAY_WAR and GATEWAY_REPLAY_BIN to the reference WAR and Go binary")
    with tempfile.TemporaryDirectory() as directory:
        composefile = Path(directory) / "compose.json"
        composefile.write_text(json.dumps(config))
        command[-1] = str(composefile)

        def compose(*args, stdin=None, capture=False):
            return subprocess.run(
                [*command, *map(str, args)],
                stdin=stdin,
                text=True,
                check=True,
                stdout=subprocess.PIPE if capture else None,
            ).stdout

        def sql(statement):
            return compose(
                "exec",
                "-T",
                "db",
                "psql",
                "-XqAt",
                "-p",
                "25439",
                "-U",
                "postgres",
                "-d",
                "logosdb",
                "-v",
                "ON_ERROR_STOP=1",
                "-c",
                statement,
                capture=True,
            ).strip()

        def ready(service, port, path):
            code = """import time,urllib.request
for _ in range(120):
    try:
        urllib.request.urlopen('http://127.0.0.1:PORT/PATH',timeout=1).close()
        break
    except OSError:
        time.sleep(1)
else:
    raise SystemExit('SERVICE readiness timeout')"""
            compose(
                "exec",
                "-T",
                "client",
                "python",
                "-c",
                code.replace("PORT", str(port)).replace("PATH", path).replace("SERVICE", service),
            )

        results = {}
        try:
            compose("up", "-d", "db", "valkey", "upstream")
            compose(
                "exec", "-T", "db", "sh", "-ec", "until pg_isready -h 127.0.0.1 -p 25439 -U postgres; do sleep 1; done"
            )
            compose("up", "-d", "java")
            ready("java", 28081, "info")
            for seed in (
                "../gateway_concurrency/seed.sql",
                "../gateway_concurrency/seed_budget.sql",
                "fixture.sql",
                "contract_fixture.sql",
            ):
                with (ROOT / seed).open() as source:
                    compose(
                        "exec",
                        "-T",
                        "db",
                        "psql",
                        "-Xq",
                        "-p",
                        "25439",
                        "-U",
                        "postgres",
                        "-d",
                        "logosdb",
                        "-v",
                        "ON_ERROR_STOP=1",
                        "-v",
                        "bench_budget_rows=10",
                        "-v",
                        "bench_budget_unfinalized=0",
                        stdin=source,
                    )
            for variant, port in (("java", 28081), ("go", 28082)):
                if variant == "go":
                    compose("stop", "java")
                compose("up", "-d", "--no-deps", "--force-recreate", variant)
                ready(variant, port, "info" if variant == "java" else "health")
                compose(
                    "exec",
                    "-T",
                    "valkey",
                    "valkey-cli",
                    "-p",
                    "26379",
                    "DEL",
                    "gw:rpm:502",
                    "gw:tpm:502",
                    "gw:tpm:sum:502",
                )
                mark = int(sql("select coalesce(max(id),0) from log_entry"))
                results[variant] = {
                    "http": json.loads(
                        compose(
                            "exec",
                            "-T",
                            "client",
                            "python",
                            "contract.py",
                            "probe",
                            port,
                            *(["--legacy"] if legacy else []),
                            capture=True,
                        )
                    )
                }
                # The public client may disconnect while the gateway is still reading final usage.
                for _ in range(50):
                    rows = json.loads(sql(LEDGER_QUERY % mark))
                    if len(rows) == sum(case.ledger is not None for case in shared_cases(legacy)) and all(
                        r["finalized"] for r in rows
                    ):
                        break
                    time.sleep(0.1)
                results[variant]["ledger"] = verify_ledger(
                    rows, results[variant]["http"], legacy, java=variant == "java"
                )
            offline = {}
            local_handoff = {}
            if not legacy:
                local_handoff = json.loads(
                    compose("exec", "-T", "client", "python", "contract.py", "handoff", capture=True)
                )
                config["services"]["go"]["environment"][
                    "LOGOS_ORCHESTRATOR_URL"
                ] = f"http://127.0.0.1:{native_contract.OFFLINE_PORT}"
                composefile.write_text(json.dumps(config))
                compose("up", "-d", "--no-deps", "--force-recreate", "go")
                ready("go", 28082, "health")
                mark = int(sql("select coalesce(max(id),0) from log_entry"))
                offline["http"] = json.loads(
                    compose("exec", "-T", "client", "python", "contract.py", "offline", capture=True)
                )
                for _ in range(50):
                    rows = json.loads(sql(LEDGER_QUERY % mark))
                    if len(rows) == len(offline["http"]) and all(row["finalized"] for row in rows):
                        break
                    time.sleep(0.1)
                offline["ledger"] = native_contract.ledger(rows)
            with war.open("rb") as war_file, binary.open("rb") as go_file:
                artifacts = {
                    "java_war_sha256": hashlib.file_digest(war_file, "sha256").hexdigest(),
                    "go_sha256": hashlib.file_digest(go_file, "sha256").hexdigest(),
                    "http_cases_per_gateway": len(shared_cases(legacy)),
                    "ledger_rows_per_gateway": len(results["go"]["ledger"]),
                }
            out.write_text(
                json.dumps(
                    {
                        "artifacts": artifacts,
                        "orchestrator_offline": offline,
                        "local_handoff": local_handoff,
                        **results,
                    },
                    indent=2,
                )
                + "\n"
            )
            for area, cases in results["java"].items():
                for name, reference in cases.items():
                    if area == "ledger" and name == "large-json" and not legacy:
                        reference = dict(reference, cost=STANDARD_COST, billing_issue=None, usage=RAW_USAGE)
                    assert results["go"][area][name] == reference, (
                        area,
                        name,
                        results["go"][area][name],
                        reference,
                        out,
                    )
            print(
                f"Verified {len(shared_cases(legacy))} HTTP cases and "
                f"{len(results['go']['ledger'])} billing rows per implementation"
            )
        finally:
            compose("down", "--volumes", "--remove-orphans")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    subs = parser.add_subparsers(dest="cmd", required=True)
    subs.add_parser("serve")
    sub = subs.add_parser("probe")
    sub.add_argument("port", type=int)
    sub.add_argument("--legacy", action="store_true")
    subs.add_parser("offline")
    subs.add_parser("handoff")
    sub = subs.add_parser("run")
    sub.add_argument("--out", type=Path, required=True)
    sub.add_argument("--legacy", action="store_true", help="exercise the earlier Java-compatible prototype")
    args = parser.parse_args()
    if args.cmd == "serve":
        ThreadingHTTPServer(("127.0.0.1", 29100), Provider).serve_forever()
    elif args.cmd == "probe":
        print(json.dumps(probe(args.port, args.legacy)))
    elif args.cmd == "handoff":
        print(json.dumps(native_contract.handoff()))
    elif args.cmd == "offline":
        print(json.dumps(native_contract.probe()))
    else:
        run(args.out, args.legacy)
