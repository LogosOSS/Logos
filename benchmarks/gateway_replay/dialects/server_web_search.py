import base64
import json


def test_history_with_server_blocks_becomes_tool_use_and_result(gateway):
    history = [
        {"role": "user", "content": "Find the asyncio docs and list the repo"},
        {
            "role": "assistant",
            "content": [
                {"type": "server_tool_use", "id": "srvtoolu_1", "name": "web_search", "input": {"query": "asyncio"}},
                {
                    "type": "web_search_tool_result",
                    "tool_use_id": "srvtoolu_1",
                    "content": [
                        {
                            "type": "web_search_result",
                            "title": "Docs",
                            "url": "https://d",
                            "encrypted_content": base64.b64encode(b"snip").decode(),
                        },
                        {
                            "type": "web_search_result",
                            "title": "Other",
                            "url": "https://o",
                            "encrypted_content": "opaque!",
                        },
                    ],
                },
                {"type": "text", "text": "Found it.", "citations": [{"type": "web_search_result_location"}]},
                {"type": "tool_use", "id": "toolu_2", "name": "Bash", "input": {"command": "ls"}},
            ],
        },
        {"role": "user", "content": [{"type": "tool_result", "tool_use_id": "toolu_2", "content": "README"}]},
    ]
    converted = gateway.search_history(history)
    assert [m["role"] for m in converted] == ["user", "assistant", "user", "assistant", "user"]
    assert converted[1]["content"] == [
        {"type": "tool_use", "id": "srvtoolu_1", "name": "web_search", "input": {"query": "asyncio"}}
    ]
    result = converted[2]["content"][0]
    assert result["tool_use_id"] == "srvtoolu_1"
    assert json.loads(result["content"]) == [
        {"title": "Docs", "url": "https://d", "snippet": "snip"},
        {"title": "Other", "url": "https://o", "snippet": ""},
    ]
    assert converted[3]["content"][0] == {"type": "text", "text": "Found it."}


def test_stream_events_rebuild_the_message(gateway):
    msg = {
        "id": "msg_1",
        "content": [
            {"type": "server_tool_use", "id": "srvtoolu_1", "name": "web_search", "input": {"query": "q"}},
            {"type": "web_search_tool_result", "tool_use_id": "srvtoolu_1", "content": []},
            {"type": "text", "text": "Answer"},
        ],
        "stop_reason": "end_turn",
        "stop_sequence": None,
        "usage": {"input_tokens": 1, "output_tokens": 2},
    }
    events = [
        json.loads(line[5:])
        for chunk in gateway.search_events(msg)
        for line in chunk.splitlines()
        if line.startswith(b"data:")
    ]
    starts = [e["content_block"] for e in events if e["type"] == "content_block_start"]
    assert [b["type"] for b in starts] == ["server_tool_use", "web_search_tool_result", "text"]
    deltas = [e["delta"] for e in events if e["type"] == "content_block_delta"]
    assert json.loads(deltas[0]["partial_json"]) == {"query": "q"}
    assert deltas[1] == {"type": "text_delta", "text": "Answer"}
    assert [e["type"] for e in events[-2:]] == ["message_delta", "message_stop"]
