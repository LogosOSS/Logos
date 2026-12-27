"""Public cloud contracts with a reachable synthetic provider and an unbound orchestrator port."""

import contextlib
import hashlib
import http.client
import json
import socket
from email import policy
from email.parser import BytesParser

NATIVE_MODEL = "contract-native-messages"
OPENAI_MODEL = "bench-cloud-model"
CHAT_USAGE = {"prompt_tokens": 100, "completion_tokens": 12, "total_tokens": 112}
ANTHROPIC_USAGE = {"input_tokens": 100, "output_tokens": 12, "cache_read_input_tokens": 30}
CACHE_SPLIT = {
    "cache_creation_input_tokens": 150,
    "cache_creation": {"ephemeral_5m_input_tokens": 100, "ephemeral_1h_input_tokens": 50},
}
MODALITY_USAGE = {
    "promptTokenCount": 100,
    "cachedContentTokenCount": 10,
    "candidatesTokenCount": 12,
    "thoughtsTokenCount": 4,
    "totalTokenCount": 116,
    "promptTokensDetails": [{"modality": "AUDIO", "tokenCount": 8}, {"modality": "IMAGE", "tokenCount": 5}],
    "cacheTokensDetails": [{"modality": "AUDIO", "tokenCount": 2}],
    "candidatesTokensDetails": [
        {"modality": "AUDIO", "tokenCount": 2},
        {"modality": "IMAGE", "tokenCount": 1},
        {"modality": "VIDEO", "tokenCount": 3},
    ],
}
AUDIO = b"\x00\x00SYNTHETIC\xff\x01"
QUESTION = "dialect contract"
OFFLINE_PORT = 29997


def encoded(obj):
    return json.dumps(obj, separators=(",", ":"), ensure_ascii=False).encode()


def sse(events):
    output = b""
    for name, data in events:
        if name:
            output += b"event: " + name.encode() + b"\n"
        output += b"data: " + (encoded(data) if data is not None else b"[DONE]") + b"\n\n"
    return output


def provider(handler, body, payload):
    """Return True only for the explicit offline fixtures. Upstream credentials identify each surface."""
    ct = handler.headers.get("Content-Type", "")
    native = handler.headers.get("x-api-key") == "synthetic-native"
    cloud = handler.headers.get("Authorization") == "Bearer bench-upstream-key"
    if not (native or cloud):
        return False
    if not (native or QUESTION in str(payload) or "multipart/" in ct):
        return False
    path = handler.path.partition("?")[0]
    kind = "application/json"
    if path == "/v1/rerank":
        assert cloud and payload["model"] == "contract-rerank"
        reply = encoded({"results": [{"index": 0, "relevance_score": 0.9}]})
    elif path.endswith("count_tokens"):
        assert native and handler.headers.get("anthropic-version") and "messages" in payload
        reply = encoded({"input_tokens": 19})
    elif path.endswith("input_tokens"):
        assert cloud and payload["input"][0]["role"] == "user"
        reply = encoded({"object": "response.input_tokens", "input_tokens": 19})
    elif "multipart/" in ct:
        assert cloud
        message = BytesParser(policy=policy.default).parsebytes(b"Content-Type: " + ct.encode() + b"\r\n\r\n" + body)
        values = {
            p.get_param("name", header="content-disposition"): p.get_payload(decode=True) for p in message.iter_parts()
        }
        if path in {"/v1/images/edits", "/v1/images/variations"}:
            assert values["model"] == b"contract-metered-image" and values["image"] == AUDIO and values["n"] == b"3"
            image = {"b64_json": "A" * (1024 * 1024 + 128)} if "size" in values else {"url": "synthetic"}
            reply = encoded({"data": [image, {"url": "second"}]})
        else:
            assert path in {"/v1/audio/transcriptions", "/v1/audio/translations"}
            assert values["model"] == OPENAI_MODEL.encode() and values["file"] == AUDIO
            metadata = {"usage": CHAT_USAGE}
            if values.get("response_format") == b"verbose_json":
                metadata = {"duration": "3.3596875", "segments": [{"start": 0.125, "end": 3.36, "text": "transcribed"}]}
            reply = encoded({"text": "transcribed", "checksum": hashlib.sha256(values["file"]).hexdigest(), **metadata})
    elif payload.get("model") == "contract-native-modalities":
        complete = {"candidates": [{"finishReason": "STOP"}], "usageMetadata": MODALITY_USAGE}
        if payload.get("stream"):
            kind = "text/event-stream"
            reply = sse(
                [
                    (None, {"candidates": [{}], "usageMetadata": {"promptTokenCount": 100}}),
                    (None, {"type": "response.completed", "response": complete}),
                    (None, None),
                ]
            )
        else:
            reply = encoded(complete)
    elif native:
        assert path == "/v1/messages" and handler.headers.get("anthropic-version")
        assert payload["model"] == NATIVE_MODEL and "stream_options" not in payload and payload["max_tokens"] > 0
        msg = {
            "id": "msg_unit",
            "model": NATIVE_MODEL,
            "role": "assistant",
            "type": "message",
            "content": [{"type": "text", "text": "provider answer"}],
            "stop_reason": "end_turn",
            "stop_sequence": None,
            "usage": ANTHROPIC_USAGE,
        }
        if "split-cache" in str(payload):
            msg["usage"] = {**ANTHROPIC_USAGE, **CACHE_SPLIT}
        if payload.get("stream"):
            kind = "text/event-stream"
            frames = [
                (
                    "message_start",
                    {"message": {**msg, "content": [], "usage": {**msg["usage"], "output_tokens": 1}}},
                ),
                ("content_block_start", {"index": 0, "content_block": {"type": "text", "text": ""}}),
                ("content_block_delta", {"index": 0, "delta": {"type": "text_delta", "text": "provider answer"}}),
                ("content_block_stop", {"index": 0}),
                ("message_delta", {"delta": {"stop_reason": "end_turn"}, "usage": {"output_tokens": 12}}),
                ("message_stop", {}),
            ]
            reply = sse([(n, {"type": n, **d}) for n, d in frames])
        else:
            reply = encoded(msg)
    else:
        assert path == "/v1/chat/completions" and payload["model"] == OPENAI_MODEL
        choice = {"index": 0, "message": {"role": "assistant", "content": "provider answer"}, "finish_reason": "stop"}
        if payload.get("stream"):
            assert payload["stream_options"]["include_usage"] is True
            kind = "text/event-stream"
            reply = sse(
                [
                    (None, {"id": "chatcmpl-unit", "choices": [{"index": 0, "delta": {"content": "provider answer"}}]}),
                    (None, {"choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}]}),
                    (None, {"choices": [], "usage": CHAT_USAGE}),
                    (None, None),
                ]
            )
        else:
            reply = encoded({"id": "chatcmpl-unit", "model": OPENAI_MODEL, "choices": [choice], "usage": CHAT_USAGE})
    handler.send_response(200)
    handler.send_header("Content-Type", kind)
    handler.send_header("Content-Length", str(len(reply)))
    handler.end_headers()
    handler.wfile.write(reply)
    return True


def call(path, payload, headers=None, method="POST", expected_type=None):
    with contextlib.closing(http.client.HTTPConnection("127.0.0.1", 28082, timeout=10)) as conn:
        h = {"Content-Type": "application/json", "x-api-key": "lg-bench-gw-0000"}
        h.update(headers or {})
        conn.request(method, path, payload if isinstance(payload, bytes) else encoded(payload), h)
        res = conn.getresponse()
        body = res.read()
        assert res.status == 200, (path, res.status, body[:300])
        if expected_type:
            assert res.getheader("Content-Type").split(";")[0] == expected_type
            if expected_type != "application/json":
                return body.decode()
        if "text/event-stream" in res.getheader("Content-Type", ""):
            return [
                json.loads(line[6:]) if line != b"data: [DONE]" else "[DONE]"
                for line in body.splitlines()
                if line.startswith(b"data: ")
            ]
        return json.loads(body)


def media_form(fields, file_key):
    parts = [
        f'--files\r\nContent-Disposition: form-data; name="{k}"\r\n\r\n{v}\r\n'.encode() for k, v in fields.items()
    ]
    parts.append(
        f'--files\r\nContent-Disposition: form-data; name="{file_key}"; filename="sample.bin"\r\n\r\n'.encode()
    )
    return b"".join(parts) + AUDIO + b"\r\n--files--\r\n"


def probe():
    with socket.socket() as conn:
        assert conn.connect_ex(("127.0.0.1", OFFLINE_PORT)) != 0, "orchestrator port unexpectedly reachable"
    results = {}
    for key, model, path in (
        ("openai-messages", OPENAI_MODEL, "/v1/messages"),
        ("native-chat", NATIVE_MODEL, "/v1/chat/completions"),
        ("native-messages", NATIVE_MODEL, "/v1/messages"),
    ):
        payload = {"model": model, "messages": [{"role": "user", "content": QUESTION}], "max_tokens": 25}
        reply = call(path, payload)
        stream = call(path, {**payload, "stream": True})
        if path.endswith("chat/completions"):
            assert reply["choices"][0]["message"]["content"] == "provider answer" and stream[-1] == "[DONE]"
            assert reply["usage"]["prompt_tokens"] == 130 and stream[-2]["usage"]["completion_tokens"] == 12
        else:
            assert reply["content"][0]["text"] == "provider answer" and stream[-1]["type"] == "message_stop"
            assert reply["usage"]["input_tokens"] == 100 and stream[-2]["usage"]["output_tokens"] == 12
        assert reply["usage"]["cost_currency"] == "USD", (key, reply)
        results[key] = reply
        results[key + "-stream"] = stream
    for model in (OPENAI_MODEL, NATIVE_MODEL):
        reply = call("/v1/messages/count_tokens", {"model": model, "messages": [{"role": "user", "content": QUESTION}]})
        assert reply["input_tokens"] == 19, reply
        results["count-" + model] = reply
    body = b"--files\r\nContent-Disposition: form-data; name=model\r\n\r\ncontract-cloud-alias\r\n"
    body += (
        b'--files\r\nContent-Disposition: form-data; name="file"; filename="a.wav"\r\nContent-Type: audio/wav\r\n\r\n'
        + AUDIO
        + b"\r\n--files--\r\n"
    )
    reply = call("/v1/audio/transcriptions", body, {"Content-Type": "multipart/form-data; boundary=files"})
    assert reply["checksum"] == hashlib.sha256(AUDIO).hexdigest()
    results["multipart"] = reply
    body = body.replace(
        b"--files--",
        b'--files\r\nContent-Disposition: form-data; name="response_format"\r\n\r\nverbose_json\r\n--files--',
    )
    reply = call("/v1/audio/transcriptions", body, {"Content-Type": "multipart/form-data; boundary=files"})
    assert reply["duration"] == "3.3596875" and "usage" not in reply
    results["multipart-duration"] = reply
    for fmt, expected, media in (
        (None, {"text": "transcribed"}, "application/json"),
        ("json", {"text": "transcribed"}, "application/json"),
        ("text", "transcribed", "text/plain"),
        ("srt", "1\n00:00:00,125 --> 00:00:03,360\ntranscribed\n", "application/x-subrip"),
        ("vtt", "WEBVTT\n\n00:00:00.125 --> 00:00:03.360\ntranscribed\n", "text/vtt"),
    ):
        fields = {"model": "contract-whisper"}
        if fmt:
            fields["response_format"] = fmt
        path = "/v1/audio/translations" if fmt == "vtt" else "/v1/audio/transcriptions"
        reply = call(
            path,
            media_form(fields, "file"),
            {"Content-Type": "multipart/form-data; boundary=files"},
            expected_type=media,
        )
        assert reply == expected, (fmt, reply)
        results[f"whisper-{fmt or 'default'}"] = reply
    for op, size in (("edits", "64x32"), ("variations", None)):
        fields = {"model": "contract-metered-image", "n": "3"}
        if size:
            fields["size"] = size
        reply = call(
            f"/v1/images/{op}", media_form(fields, "image"), {"Content-Type": "multipart/form-data; boundary=files"}
        )
        assert len(reply["data"]) == 2 and reply["data"][1] == {"url": "second"}
        assert round(reply["usage"]["cost"] * 1e8) == (4096 if size else 1000)
        assert reply["usage"]["cost_currency"] == "USD"
        if size:
            assert reply["data"][0]["b64_json"] == "A" * (1024 * 1024 + 128)
        results[f"image-{op}"] = len(reply["data"])
    reply = call("/v1/rerank", {"model": "contract-rerank", "query": QUESTION, "documents": ["example"]})
    assert reply == {"results": [{"index": 0, "relevance_score": 0.9}]}
    results["rerank"] = reply
    reply = call(
        "/v1/chat/completions",
        {"model": OPENAI_MODEL, "messages": [{"role": "user", "content": QUESTION}]},
        {"logos-context": "contract-no-answer"},
    )
    assert reply["choices"][0]["message"]["content"] == "provider answer"
    results["context-miss"] = reply
    for stream in (False, True):
        body = {
            "model": NATIVE_MODEL,
            "messages": [{"role": "user", "content": "split-cache"}],
            "max_tokens": 25,
            "stream": stream,
        }
        reply = call("/v1/messages", body)
        reported = reply[-2]["usage"] if stream else reply["usage"]
        assert round(reported["cost"] * 1e8) == 4540
        results[f"split-cache-{stream}"] = reply
    for stream in (False, True):
        reply = call(
            "/v1/responses",
            {"model": "contract-native-modalities", "input": QUESTION, "stream": stream},
            {"Logos-Context": "native-modalities"},
        )
        if stream:
            assert "usage" not in reply[0]
            reply = reply[1]["response"]
        assert reply["usageMetadata"] == MODALITY_USAGE and round(reply["usage"]["cost"] * 1e8) == 265, reply
        results[f"modality-{stream}"] = reply
    return results


def ledger(rows):
    assert len(rows) == 23, rows
    for idx, row in enumerate(rows):
        assert row["status"] == "success" and row["finalized"] and row["ordered"] and row["key"] == 501, row
        if idx >= 21:
            expected = {
                "prompt_tokens": 100,
                "prompt_cached_tokens": 10,
                "completion_tokens": 16,
                "completion_reasoning_tokens": 4,
                "prompt_audio_tokens": 8,
                "prompt_image_tokens": 5,
                "completion_audio_tokens": 2,
                "completion_image_tokens": 1,
                "completion_video_tokens": 3,
                "prompt_cache_read_audio_tokens": 2,
                "billed_requests": 1,
            }
            assert all(row["usage"].get(k) == v for k, v in expected.items()) and row["cost"] == 265, row
        elif idx >= 19:
            assert (
                row["usage"]["prompt_cache_write_tokens"] == 100 and row["usage"]["prompt_cache_write_1h_tokens"] == 50
            ), row
            assert row["usage"]["usage_shape_disjoint"] == 1 and row["cost"] == 4540, row
        elif idx == 18:
            assert row["usage"]["billed_requests"] == 1 and row["cost"] == 3440, row
            assert row["usage"]["billed_input_characters"] == len(QUESTION), row
            assert row["usage"]["billed_output_characters"] == len("provider answer"), row
        elif idx == 17:
            assert row["usage"] == {"billed_requests": 1} and row["cost"] == 731, row
        elif idx in (15, 16):
            expected = {"image_generation_request": 1, "billed_output_images": 2}
            if idx == 15:
                expected["billed_output_pixels"] = 4096
            assert row["usage"] == expected and row["cost"] == (4096 if idx == 15 else 1000), row
        elif 9 <= idx <= 14:
            assert row["usage"] == {"audio_milliseconds": 3360, "billed_requests": 1} and row["cost"] == 6720, row
        elif idx in (6, 7):
            assert row["cost"] == 0 and not row["usage"], row
        else:
            expected = 3590 if idx in (2, 3, 4, 5) else 3440
            assert (
                row["cost"] == expected
                and row["usage"]["prompt_tokens"] == 100
                and row["usage"]["completion_tokens"] == 12
            ), row
        row.pop("id")
    return rows


def handoff():
    """Inspect the real scheduler handoff for a model registered on cloud and two GPU workers."""
    spoof = {"X-Logos-Gateway-Local-Deployment": "659/501"}
    results = {}
    for path in ("/v1/chat/completions", "/jobs/v1/chat/completions"):
        for name, headers, want in (
            ("pinned", {"X-Logos-Provider": "503"}, "659/503"),
            ("all-local", {"x-api-key": "lg-contract-local"}, "659/~503,660"),
        ):
            reply = call(path, {"model": "contract-mixed-handoff", "contract": "handoff"}, {**headers, **spoof})
            assert reply["route"] == "orchestrator" and reply["local_selection"] == want, reply
            results[f"{name} {path}"] = reply
    reply = call("/v1/chat/completions", {"messages": [], "contract": "handoff"}, spoof)
    assert reply["route"] == "orchestrator" and reply["local_selection"] is None, reply
    results["automatic"] = reply
    return results
