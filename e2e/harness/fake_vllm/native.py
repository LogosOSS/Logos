"""Small deterministic Messages and Responses wire fixtures for a local model lane."""

import json
import socket
import threading
import uuid

_attempt_lock = threading.Lock()


def serve(handler, lane, path, body):
    if lane.sleeping or not lane.ready:
        handler._send(503, {"error": {"message": "engine unavailable"}})
        return
    messages = path == "/v1/messages"
    try:
        if messages:
            prompt = body["messages"][-1]["content"][0]["text"]
        else:
            prompt = body["input"][-1]["content"][0]["text"]
        if not isinstance(prompt, str) or body.get("model") != lane.model:
            raise ValueError("invalid input")
    except (IndexError, KeyError, TypeError, ValueError):
        handler._send(400, {"error": {"message": "expected a local model and structured text input"}})
        return

    recovery_attempt = 0
    if not messages and body.get("stream") and body.get("metadata") == {"logos_sim_probe": "fail_before_headers"}:
        with _attempt_lock:
            recovery_attempt = getattr(lane, "native_recovery_attempt", 0) + 1
            lane.native_recovery_attempt = recovery_attempt
        if recovery_attempt == 1:
            handler.close_connection = True
            handler.connection.shutdown(socket.SHUT_RDWR)
            return
    pieces = ["Received ", prompt]
    text = "".join(pieces)
    usage = {"input_tokens": 9, "output_tokens": 4}
    lane.requests_total += 1
    lane.prompt_tokens_total += 9
    lane.generation_tokens_total += 4
    if messages:
        final = {
            "id": "msg_" + uuid.uuid4().hex,
            "type": "message",
            "model": lane.model,
            "role": "assistant",
            "content": [{"type": "text", "text": text}],
            "stop_reason": "end_turn",
            "usage": usage,
        }
        events = [
            (
                "message_start",
                {"message": {**final, "content": [], "stop_reason": None, "usage": {**usage, "output_tokens": 0}}},
            ),
            ("content_block_start", {"index": 0, "content_block": {"type": "text", "text": ""}}),
            *(("content_block_delta", {"index": 0, "delta": {"type": "text_delta", "text": part}}) for part in pieces),
            ("content_block_stop", {"index": 0}),
            ("message_delta", {"delta": {"stop_reason": "end_turn"}, "usage": {"output_tokens": 4}}),
            ("message_stop", {}),
        ]
    else:
        item = {
            "id": "msg_" + uuid.uuid4().hex,
            "type": "message",
            "role": "assistant",
            "status": "completed",
            "content": [{"type": "output_text", "text": text, "annotations": []}],
        }
        final = {
            "id": "resp_" + uuid.uuid4().hex,
            "object": "response",
            "model": lane.model,
            "status": "completed",
            "output": [item],
            "usage": {**usage, "total_tokens": 13},
        }
        if recovery_attempt:
            final["metadata"] = {"logos_sim_attempt": str(recovery_attempt)}
        index = {"output_index": 0, "content_index": 0, "item_id": item["id"]}
        events = [
            ("response.created", {"response": {**final, "status": "in_progress", "output": [], "usage": None}}),
            *(("response.output_text.delta", {**index, "delta": part}) for part in pieces),
            ("response.output_text.done", {**index, "text": text}),
            ("response.completed", {"response": final}),
        ]
    if not body.get("stream"):
        handler._send(200, final)
        return

    handler.send_response(200)
    handler.send_header("Content-Type", "text/event-stream")
    handler.send_header("Transfer-Encoding", "chunked")
    handler.end_headers()
    for seq, (name, data) in enumerate(events):
        if not messages:
            data["sequence_number"] = seq
        raw = json.dumps({"type": name, **data}).encode()
        frame = b"event: " + name.encode() + b"\ndata: " + raw + b"\n\n"
        handler.wfile.write(f"{len(frame):x}\r\n".encode() + frame + b"\r\n")
        handler.wfile.flush()
    handler.wfile.write(b"0\r\n\r\n")
    handler.wfile.flush()
