"""Unit tests for streaming TTFT parsing in the overhead benchmark."""

from __future__ import annotations

import json
import time
from collections.abc import Iterable
from types import SimpleNamespace

import pytest
import run_benchmark
from run_benchmark import _sse_content_ttft_ns


class _FakeStreamResponse:
    def __init__(self, chunks: Iterable[bytes]) -> None:
        self._chunks = chunks

    def iter_bytes(self):
        yield from self._chunks


def test_sse_ttft_ignores_schedule_comment_and_stamps_content() -> None:
    content = {
        "id": "x",
        "object": "chat.completion.chunk",
        "choices": [{"index": 0, "delta": {"role": "assistant", "content": "hi"}, "finish_reason": None}],
    }
    body = (
        b": logos-schedule ettft=0.01\n\n"
        b": keepalive\n\n" + f"data: {json.dumps(content)}\n\n".encode() + b"data: [DONE]\n\n"
    )
    t0 = time.perf_counter_ns()
    ns = _sse_content_ttft_ns(_FakeStreamResponse([body]), t0)
    assert ns >= 0


def test_sse_ttft_rejects_error_event() -> None:
    err = {"error": {"message": "boom", "type": "server_error"}}
    body = f"data: {json.dumps(err)}\n\n".encode()
    with pytest.raises(RuntimeError, match="error event"):
        _sse_content_ttft_ns(_FakeStreamResponse([body]), time.perf_counter_ns())


def test_sse_ttft_rejects_comment_only_stream() -> None:
    body = b": logos-schedule ettft=0.01\n\n: keepalive\n\n"
    with pytest.raises(RuntimeError, match="no content delta"):
        _sse_content_ttft_ns(_FakeStreamResponse([body]), time.perf_counter_ns())


@pytest.mark.parametrize("newline", [b"\n", b"\r", b"\r\n"])
def test_sse_ttft_stamps_first_complete_multiline_delta(monkeypatch, newline: bytes) -> None:
    now = 100
    monkeypatch.setattr(run_benchmark, "time", SimpleNamespace(perf_counter_ns=lambda: now))

    def chunks():
        nonlocal now
        yield b": keepalive" + newline * 2
        yield b'data: {"choices":[{"delta":{"role":"assistant"}}]}' + newline * 2
        now = 125
        event = newline.join([b": schedule", b'data: {"choices":', b": note", b'data: [{"delta":{"content":"hi"}}]}'])
        for byte in event + newline * 2:
            yield bytes([byte])
        now = 200
        yield b'data: {"choices":[{"delta":{"content":"again"}}]}' + newline * 2
        yield b"data: [DONE]" + newline * 2

    assert _sse_content_ttft_ns(_FakeStreamResponse(chunks()), 100) == 25


@pytest.mark.parametrize("newline", [b"\n", b"\r", b"\r\n"])
def test_sse_ttft_rejects_late_multiline_error_after_content(newline: bytes) -> None:
    error = newline.join([b": comment", b'data: {"error":', b'data: {"message":"failed"}}'])
    chunks = [b'data: {"choices":[{"delta":{"content":"ok"}}]}\n\n']
    chunks.extend(bytes([byte]) for byte in error + newline * 2)
    chunks.append(b"data: [DONE]\n\n")
    with pytest.raises(RuntimeError, match="error event"):
        _sse_content_ttft_ns(_FakeStreamResponse(chunks), time.perf_counter_ns())


def test_sse_ttft_rejects_malformed_event_after_content() -> None:
    chunks = [b'data: {"choices":[{"delta":{"content":"hi"}}]}\n\n', b'data: {"error":\n\n']
    with pytest.raises(RuntimeError, match="invalid event data"):
        _sse_content_ttft_ns(_FakeStreamResponse(chunks), time.perf_counter_ns())


@pytest.mark.parametrize("tail", [b"", b"data: [DONE]\n", b'data: {"error":'])
def test_sse_ttft_rejects_truncated_completion(tail: bytes) -> None:
    chunks = [b'data: {"choices":[{"delta":{"content":"hi"}}]}\n\n', tail]
    with pytest.raises(RuntimeError, match="missing the final"):
        _sse_content_ttft_ns(_FakeStreamResponse(chunks), time.perf_counter_ns())
