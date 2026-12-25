"""CSV workload playback through an in-memory streaming transport."""

import asyncio
import csv
import importlib.util
import json
import sys
from pathlib import Path

import httpx

_PATH = Path(__file__).resolve().parents[1] / "benchmark_logos.py"
_spec = importlib.util.spec_from_file_location("benchmark_logos_csv", _PATH)
bm = importlib.util.module_from_spec(_spec)
sys.modules[_spec.name] = bm
_spec.loader.exec_module(bm)


def test_csv_replay_keeps_responses_and_usage_with_their_request(tmp_path, monkeypatch):
    source = tmp_path / "workload.csv"
    bodies = {name: {"model": name, "messages": [{"role": "user", "content": "hi"}]} for name in ("model-a", "model-b")}
    with source.open("w", newline="", encoding="utf-8") as handle:
        writer = csv.writer(handle)
        writer.writerow(["request_id", "arrival_offset", "mode", "priority", "body_json"])
        for i, body in enumerate(bodies.values(), 1):
            writer.writerow([f"csv-{i}", 0, "interactive", "high", json.dumps(body)])
    entries = bm._load_csv(source, None)
    sent = {}

    async def respond(request):
        payload = json.loads(request.content)
        model = payload["model"]
        sent[model] = payload
        if model == "model-a":
            text, tokens = "hello", 2
        else:
            text, tokens = "welcome", 4
        events = [
            {"choices": [{"delta": {"content": text[:3]}}]},
            {"choices": [{"delta": {"content": text[3:]}}]},
            {
                "choices": [{"delta": {}, "finish_reason": "stop"}],
                "usage": {"prompt_tokens": 3, "completion_tokens": tokens, "total_tokens": 3 + tokens},
            },
        ]
        data = "".join(f"data: {json.dumps(event)}\r\n\r\n" for event in events)
        return httpx.Response(200, text=data + "data: [DONE]\r\n\r\n")

    monkeypatch.setattr(bm, "_build_load_client", lambda _: httpx.AsyncClient(transport=httpx.MockTransport(respond)))
    results = asyncio.run(
        bm.run_concurrent(entries, "https://example.invalid", None, bm._NullTracker(), 2, 2, "logos", {})
    )
    assert sorted(r.request_id for r in results) == ["csv-1", "csv-2"]
    for entry in entries:
        name = entry.body["model"]
        body = bodies[name]
        assert entry.body == body
        assert sent[name] == {
            **body,
            "stream": True,
            "stream_options": {"include_usage": True},
            "mode": "interactive",
            "priority": 10,
        }
    output = tmp_path / "results.csv"
    # Reverse the input order without relying on task scheduling.
    bm.write_detailed(output, sorted(results, key=lambda r: r.request_id, reverse=True))
    with output.open(newline="", encoding="utf-8") as handle:
        rows = {r["request_id"]: r for r in csv.DictReader(handle)}
    assert set(rows) == {"csv-1", "csv-2"}
    for key, model, text, tokens in [("csv-1", "model-a", "hello", "2"), ("csv-2", "model-b", "welcome", "4")]:
        row = rows[key]
        assert row["model"] == model and row["response_text"] == text
        assert row["prompt_tokens"] == "3" and row["completion_tokens"] == tokens
        assert row["total_tokens"] == str(3 + int(tokens))
        assert row["finish_reason"] == "stop" and not row["error"]


def test_csv_replay_matches_server_ids_and_optional_totals_when_requests_finish_out_of_order(tmp_path, monkeypatch):
    entries = [
        bm.WorkloadEntry(f"row-{i}", 0, {"model": "shared", "messages": [{"role": "user", "content": prompt}]})
        for i, prompt in enumerate(("first", "second", "no-id", "rejected"), 1)
    ]
    second = asyncio.Event()
    replies = []

    async def respond(request):
        prompt = json.loads(request.content)["messages"][0]["content"]
        if prompt == "first":
            await asyncio.wait_for(second.wait(), timeout=2)
        elif prompt == "second":
            second.set()
        elif prompt == "rejected":
            return httpx.Response(503, headers={"X-Request-ID": "srv-error"}, text="unavailable")
        replies.append(prompt)
        headers = {} if prompt == "no-id" else {"X-Request-ID": "srv-2" if prompt == "first" else "srv-1"}
        usage = {"prompt_tokens": 3, "completion_tokens": 2}
        if prompt == "no-id":
            usage = {"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}
        content = {"choices": [{"delta": {"content": prompt}}]}
        final = {"choices": [], "usage": usage}
        data = f"data: {json.dumps(content)}\n\ndata: {json.dumps(final)}\n\n"
        if prompt == "second":
            data += 'data: {"choices":[],"usage":{"total_tokens":5}}\n\n'
        data += "data: [DONE]\n\n"
        return httpx.Response(200, headers=headers, text=data)

    monkeypatch.setattr(bm, "_build_load_client", lambda _: httpx.AsyncClient(transport=httpx.MockTransport(respond)))
    results = asyncio.run(
        bm.run_concurrent(entries, "https://example.invalid", None, bm._NullTracker(), 2, 2, "logos", {})
    )
    assert replies.index("second") < replies.index("first")
    output = tmp_path / "responses.csv"
    bm.write_detailed(output, results)
    with output.open(newline="", encoding="utf-8") as handle:
        rows = {r["request_id"]: r for r in csv.DictReader(handle)}
    assert set(rows) == {"row-1", "row-2", "row-3", "row-4"}
    assert rows["row-1"]["server_request_id"] == "srv-2"
    assert rows["row-1"]["response_text"] == "first"
    assert rows["row-1"]["total_tokens"] == ""
    assert rows["row-2"]["server_request_id"] == "srv-1"
    assert rows["row-2"]["response_text"] == "second"
    assert rows["row-2"]["prompt_tokens"] == "3"
    assert rows["row-2"]["completion_tokens"] == "2"
    assert rows["row-2"]["total_tokens"] == "5"
    assert rows["row-3"]["server_request_id"] == "" and not rows["row-3"]["error"]
    assert rows["row-3"]["total_tokens"] == "0"
    assert rows["row-4"]["server_request_id"] == "srv-error" and rows["row-4"]["error"] == "unavailable"


def test_direct_replay_keeps_a_streaming_body_free_of_runner_metadata(tmp_path, monkeypatch):
    body = {
        "model": "shared",
        "messages": [{"role": "user", "content": "hi"}],
        "stream": True,
        "stream_options": {"include_usage": True},
    }
    source = tmp_path / "workload.csv"
    with source.open("w", newline="", encoding="utf-8") as handle:
        writer = csv.writer(handle)
        writer.writerow(["request_id", "arrival_offset", "mode", "priority", "body_json"])
        writer.writerow(["row-1", 0, "interactive", "high", json.dumps(body)])
    entries = bm._load_csv(source, None)
    sent = []

    async def respond(request):
        sent.append((json.loads(request.content), request.headers.get("logos_key")))
        return httpx.Response(200, text='data: {"choices":[{"delta":{"content":"hi"}}]}\n\ndata: [DONE]\n\n')

    monkeypatch.setattr(bm, "_build_load_client", lambda _: httpx.AsyncClient(transport=httpx.MockTransport(respond)))
    results = asyncio.run(
        bm.run_concurrent(entries, "https://example.invalid", "fixture-key", bm._NullTracker(), 2, 1, "sllm", {})
    )
    assert entries[0].body == body
    assert sent == [(body, None)]
    assert results[0].success and results[0].response_text == "hi"
