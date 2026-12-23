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
        assert row["finish_reason"] == "stop" and not row["error"]
