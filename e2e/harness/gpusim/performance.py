"""Optional timing and event model below the real worker's vLLM boundary."""

from __future__ import annotations

import fcntl
import json
import math
import os
import threading
import time
import uuid
from contextlib import closing
from pathlib import Path
from typing import Any

from harness.gpusim import state as gpustate
from harness.gpusim.aisim import AisimLane, LaneUnavailable, RequestRejected

DEFAULT_PROFILE = Path(__file__).with_name("timing_profiles") / "dual_ada_v1.json"


def load_timing_profile(path: Path = DEFAULT_PROFILE) -> dict[str, Any]:
    profile = json.loads(path.read_text())
    if profile.get("schema_version") != 1 or not profile.get("synthetic"):
        raise ValueError("unsupported synthetic timing profile")
    for model, values in profile["models"].items():
        for key in ("cold_start_s", "wake_s", "prefill_tokens_s", "decode_tokens_s"):
            if not math.isfinite(float(values[key])) or float(values[key]) <= 0:
                raise ValueError(f"invalid {key} for {model}")
        if not math.isfinite(float(values["concurrency_slowdown"])) or float(values["concurrency_slowdown"]) < 0:
            raise ValueError(f"invalid concurrency slowdown for {model}")
    return profile


def record_event(kind: str, lane: Any, **extra: Any) -> None:
    target = os.environ.get("LOGOS_SIM_EVENTS_FILE")
    if not target:
        return
    state = gpustate.load()
    memory = [
        {"device": d.index, "used_mb": state.used_mb(d.index), "total_mb": d.memory_total_mb} for d in state.devices
    ]
    event = {
        "event": kind,
        "at": time.time(),
        "model": lane.model,
        "pid": os.getpid(),
        "memory": memory,
        "gpu_devices": sorted(lane.awake_by_device),
        **extra,
    }
    path = Path(target)
    path.parent.mkdir(parents=True, exist_ok=True)
    with path.open("a") as output:
        fcntl.flock(output.fileno(), fcntl.LOCK_EX)
        output.write(json.dumps(event) + "\n")
        output.flush()
        fcntl.flock(output.fileno(), fcntl.LOCK_UN)


class PerformanceTiming:
    """Expose the lane scheduler's generated tokens and occupancy through vLLM's HTTP surface."""

    def __init__(self, model: str, max_model_len: int, max_num_seqs: int, max_num_batched_tokens: int, block_size: int):
        self.values = load_timing_profile(Path(os.environ["LOGOS_SIM_TIMING_PROFILE"]))["models"][model]
        self.speed = float(os.environ.get("LOGOS_SIM_TIME_FACTOR", "1"))
        if not math.isfinite(self.speed) or self.speed <= 0:
            raise ValueError("LOGOS_SIM_TIME_FACTOR must be finite and positive")
        if min(max_model_len, max_num_seqs, max_num_batched_tokens, block_size) <= 0:
            raise ValueError("AISim engine limits must be positive")
        self.max_model_len = max_model_len
        self.engine = AisimLane(
            {
                **{name: self.values[name] for name in ("prefill_tokens_s", "decode_tokens_s", "concurrency_slowdown")},
                "time_factor": self.speed,
                "max_model_len": max_model_len,
                "max_num_seqs": min(max_num_seqs, 8),
                "max_num_batched_tokens": max_num_batched_tokens,
                "block_size": block_size,
                "num_gpu_blocks": (max_model_len + block_size - 1) // block_size,
            }
        )
        self.lock = threading.Lock()
        self.ttfts: list[float] = []
        self.totals: list[float] = []
        self.ready_recorded = False

    def complete(self, handler: Any, lane: Any, path: str, body: dict[str, Any]) -> None:
        chat = path.endswith("/chat/completions")
        try:
            tokens = int(body.get("max_completion_tokens", body.get("max_tokens", 16)))
            if tokens < 1:
                raise ValueError("output must contain at least one token")
            prompt = (
                sum(len(str(m.get("content", "")).split()) for m in body.get("messages", []))
                if chat
                else len(str(body.get("prompt", "")).split())
            ) or 16
        except (ValueError, TypeError, AttributeError):
            handler._send(400, {"error": {"message": "Invalid prompt or token limit", "type": "invalid_request_error"}})
            return
        if prompt + tokens > self.max_model_len:
            handler._send(
                400, {"error": {"message": "Request exceeds the model context", "type": "invalid_request_error"}}
            )
            return
        started = time.monotonic()
        emitted = 0
        request_id = "cmpl-" + uuid.uuid4().hex[:24]
        created = int(time.time())
        streaming = False
        try:
            with closing(self.engine.generate(prompt, tokens, handler.connection)) as output:
                for count in output:
                    first = emitted == 0
                    if first:
                        ttft = time.monotonic() - started
                        with self.lock:
                            lane.requests_total += 1
                            lane.prompt_tokens_total += prompt
                        if body.get("stream"):
                            handler.send_response(200)
                            handler.send_header("Content-Type", "text/event-stream")
                            handler.send_header("Cache-Control", "no-cache")
                            handler.send_header("Connection", "close")
                            handler.end_headers()
                            handler.close_connection = True
                            streaming = True
                    emitted += count
                    with self.lock:
                        lane.generation_tokens_total += count
                    if streaming:
                        chunk = handler._stream_chunk(
                            chat, request_id, created, lane.model, " ".join(["token"] * count), first=first
                        )
                        handler.wfile.write(b"data: " + json.dumps(chunk).encode() + b"\n\n")
                        handler.wfile.flush()
            if streaming:
                stop = handler._stream_stop(chat, request_id, created, lane.model)
                stop["usage"] = {
                    "prompt_tokens": prompt,
                    "completion_tokens": emitted,
                    "total_tokens": prompt + emitted,
                }
                handler.wfile.write(b"data: " + json.dumps(stop).encode() + b"\n\ndata: [DONE]\n\n")
                handler.wfile.flush()
            else:
                handler._send(
                    200, handler._final_payload(chat, request_id, created, lane.model, prompt, ["token"] * emitted)
                )
            with self.lock:
                self.ttfts.append(ttft)
                self.totals.append(time.monotonic() - started)
        except (BrokenPipeError, ConnectionResetError):
            pass
        except (LaneUnavailable, RequestRejected) as exc:
            if streaming:
                handler.close_connection = True
            elif isinstance(exc, RequestRejected):
                handler._send(400, {"error": {"message": str(exc), "type": "invalid_request_error"}})
            else:
                handler._send(503, {"error": {"message": str(exc), "type": "service_unavailable"}})

    def metrics(self, lane: Any) -> str:
        label = f'{{model_name="{lane.model}"}}'
        running, waiting, cache_usage = self.engine.stats
        lines = [
            f"vllm:num_requests_waiting{label} {waiting}",
            f"vllm:num_requests_running{label} {running}",
            f"vllm:gpu_cache_usage_perc{label} {cache_usage}",
            f"vllm:prompt_tokens_total{label} {lane.prompt_tokens_total}",
            f"vllm:generation_tokens_total{label} {lane.generation_tokens_total}",
        ]
        with self.lock:
            samples = {
                "time_to_first_token_seconds": list(self.ttfts),
                "e2e_request_latency_seconds": list(self.totals),
            }
        for name, values in samples.items():
            metric = f"vllm:{name}"
            for bound in [0.01, 0.05, 0.1, 0.5, 1, 2, 5, 10, 30, 60, float("inf")]:
                upper = "+Inf" if math.isinf(bound) else str(bound)
                lines.append(
                    f'{metric}_bucket{{model_name="{lane.model}",le="{upper}"}} ' f"{sum(v <= bound for v in values)}"
                )
            lines.extend([f"{metric}_sum{label} {sum(values)}", f"{metric}_count{label} {len(values)}"])
        return "\n".join(lines) + "\n"
