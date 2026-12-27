"""Measure one local vLLM text API server in an isolated Linux GPU container."""

from __future__ import annotations

import argparse
import json
import os
import re
import signal
import socket
import statistics
import subprocess
import sys
import time
from importlib.metadata import version
from pathlib import Path
from urllib import error, request

HOST = "127.0.0.1"
STREAM_TOKENS = 8
STREAM_COUNT = 10
ENGINE_ARGS = [
    "--tensor-parallel-size",
    "1",
    "--dtype",
    "auto",
    "--gpu-memory-utilization",
    "0.5",
    "--max-model-len",
    "4096",
    "--max-num-seqs",
    "8",
    "--kv-cache-memory-bytes",
    "1G",
    "--attention-config.backend",
    "TRITON_ATTN",
    "--enable-prefix-caching",
    "--enable-prompt-tokens-details",
    "--enable-sleep-mode",
    "--enable-auto-tool-choice",
    "--tool-call-parser",
    "hermes",
    "--mm-processor-cache-gb",
    "4",
    "--enforce-eager",
    "--language-model-only",
    "--allowed-media-domains",
    "logos-media-disabled.invalid",
]


def check_cached_model(model: str, revision: str) -> Path:
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*", model):
        raise ValueError("--model must be a Hugging Face owner/repository identifier")
    if not re.fullmatch(r"[0-9a-f]{40}", revision):
        raise ValueError("--revision must be a full lowercase model commit")
    home = os.environ.get("HF_HOME")
    if not home:
        raise ValueError("HF_HOME must contain the pre-staged Hugging Face cache")
    hub = Path(home).resolve() / "hub"
    snapshot = hub / ("models--" + model.replace("/", "--")) / "snapshots" / revision
    if not (snapshot / "config.json").is_file():
        raise ValueError("The pinned model configuration is missing from HF_HOME/hub")
    return hub


def server_env(server: str, hub: Path) -> dict[str, str]:
    return dict(
        os.environ,
        HF_HUB_CACHE=str(hub),
        HUGGINGFACE_HUB_CACHE=str(hub),
        TRANSFORMERS_CACHE=str(hub),
        HF_HUB_OFFLINE="1",
        TRANSFORMERS_OFFLINE="1",
        HF_HUB_DISABLE_TELEMETRY="1",
        VLLM_NO_USAGE_STATS="1",
        DO_NOT_TRACK="1",
        RAY_USAGE_STATS_ENABLED="0",
        TOKENIZERS_PARALLELISM="false",
        VLLM_SERVER_DEV_MODE="1",
        VLLM_USE_RUST_FRONTEND="1" if server == "rust" else "0",
        VLLM_MEDIA_URL_ALLOW_REDIRECTS="1" if server == "rust" else "0",
    )


class NoRedirect(request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


class LocalAPI:
    def __init__(self, port: int):
        self.url = f"http://{HOST}:{port}"
        self.opener = request.build_opener(request.ProxyHandler({}), NoRedirect())

    def open(self, path: str, payload=None, timeout: float = 120):
        req = request.Request(
            self.url + path,
            data=json.dumps(payload).encode() if payload is not None else None,
            headers={"Content-Type": "application/json"},
        )
        return self.opener.open(req, timeout=timeout)

    def json(self, path: str):
        with self.open(path) as response:
            return json.load(response)

    def post(self, path: str):
        with self.open(path, {}) as response:
            if response.status != 200:
                raise ValueError(f"{path} returned {response.status}")

    def sleeping(self) -> bool:
        value = self.json("/is_sleeping")
        if isinstance(value, dict):
            value = value.get("is_sleeping")
        if type(value) is not bool:
            raise ValueError("Invalid /is_sleeping response")
        return value

    def wait_state(self, sleeping: bool):
        deadline = time.monotonic() + 120
        while self.sleeping() != sleeping:
            if time.monotonic() >= deadline:
                raise ValueError("Timed out waiting for the engine sleep state")
            time.sleep(0.1)


def check_version(info: dict, server: str, installed: str):
    if not isinstance(info, dict) or info.get("version") != installed:
        raise ValueError("The engine /version does not match the installed vLLM package")
    if server == "rust":
        if info.get("rust_frontend_version") != installed:
            raise ValueError("The Rust API server does not report the matching vLLM version")
    elif "rust_frontend_version" in info:
        raise ValueError("The Python run contacted a Rust API server")


def completion_tokens(usage) -> int | None:
    tokens = usage.get("completion_tokens") if isinstance(usage, dict) else None
    return tokens if type(tokens) is int else None


def completion(api: LocalAPI, model: str):
    payload = {"model": model, "prompt": "Hello", "temperature": 0, "max_tokens": 1}
    with api.open("/v1/completions", payload) as response:
        result = json.load(response)
    choices = result.get("choices") or []
    content = choices[0].get("text") if choices else None
    if result.get("model") != model or not isinstance(content, str) or not content:
        raise ValueError("Completion did not return text from the requested model")
    if completion_tokens(result.get("usage")) != 1:
        raise ValueError("Completion did not report one generated token")


def chat(api: LocalAPI, model: str) -> dict[str, float]:
    payload = {
        "model": model,
        "messages": [{"role": "user", "content": "Count to one hundred, starting at one."}],
        "temperature": 0,
        "max_tokens": STREAM_TOKENS,
        "stream": True,
        "stream_options": {"include_usage": True},
    }
    start = time.perf_counter()
    first = None
    usage = None
    done = finished = False
    with api.open("/v1/chat/completions", payload) as response:
        if response.headers.get_content_type() != "text/event-stream":
            raise ValueError("Chat did not return an SSE stream")
        for line in response:
            if time.perf_counter() - start > 120:
                raise ValueError("Chat stream exceeded its deadline")
            if not line.startswith(b"data:"):
                continue
            data = line[5:].strip()
            if data == b"[DONE]":
                done = True
                break
            event = json.loads(data)
            if event.get("model") != model or "error" in event:
                raise ValueError("Unexpected model or error event in chat stream")
            if event.get("usage") is not None:
                usage = completion_tokens(event["usage"])
            for choice in event["choices"]:
                text = choice.get("delta", {}).get("content")
                if isinstance(text, str) and text and first is None:
                    first = time.perf_counter() - start
                if choice.get("finish_reason"):
                    finished = True
    if first is None or not done or not finished or usage != STREAM_TOKENS:
        raise ValueError("Incomplete chat stream: expected text, finish reason, exact token usage and [DONE]")
    return {"ttft_ms": first * 1000, "duration_ms": (time.perf_counter() - start) * 1000}


def warm_samples(api: LocalAPI, model: str) -> dict:
    samples = [chat(api, model) for _ in range(STREAM_COUNT)]
    return {"samples": samples, "median": {key: statistics.median(s[key] for s in samples) for key in samples[0]}}


def wait_ready(api: LocalAPI, process: subprocess.Popen, deadline: float):
    while time.perf_counter() < deadline:
        if process.poll() is not None:
            raise ValueError(f"vLLM exited before readiness with status {process.returncode}")
        try:
            with api.open("/health", timeout=1) as response:
                if response.status == 200:
                    return
        except (OSError, error.URLError):
            pass
        time.sleep(0.15)
    raise ValueError("vLLM did not become ready before the startup deadline")


def measure(api: LocalAPI, model: str, server: str, installed: str, started: float, ready: float) -> dict:
    info = api.json("/version")
    check_version(info, server, installed)
    if api.sleeping():
        raise ValueError("The newly started engine reported it was asleep")
    first = time.perf_counter()
    completion(api, model)
    completed = time.perf_counter()
    for _ in range(2):
        chat(api, model)
    before = warm_samples(api, model)
    start = time.perf_counter()
    api.post("/sleep?level=1")
    api.wait_state(True)
    slept = time.perf_counter()
    api.post("/wake_up")
    api.wait_state(False)
    api.post("/reset_mm_cache")
    woke = time.perf_counter()
    completion(api, model)
    return {
        "version": info,
        "process_start": {
            "ready_seconds": ready - started,
            "first_completion_seconds": completed - started,
            "first_completion_request_seconds": completed - first,
        },
        "warm_before_sleep": before,
        "sleep_seconds": slept - start,
        "wake_and_reset_seconds": woke - slept,
        "warm_after_wake": warm_samples(api, model),
    }


def stop_server(process: subprocess.Popen):
    try:
        os.killpg(process.pid, signal.SIGTERM)
    except ProcessLookupError:
        pass
    try:
        process.wait(timeout=20)
    except subprocess.TimeoutExpired:
        pass
    # The API process may exit first and leave a GPU worker in its process group.
    try:
        os.killpg(process.pid, signal.SIGKILL)
    except ProcessLookupError:
        pass
    process.wait()


def run(model: str, revision: str, server: str, port: int, timeout: int) -> dict:
    hub = check_cached_model(model, revision)
    if not 1 <= port <= 65535 or timeout < 1:
        raise ValueError("Choose a valid port and a positive startup timeout")
    with socket.socket() as check:
        check.bind((HOST, port))
    installed = version("vllm")
    command = [
        "vllm",
        "serve",
        model,
        "--revision",
        revision,
        "--tokenizer-revision",
        revision,
        "--host",
        HOST,
        "--port",
        str(port),
        *ENGINE_ARGS,
    ]
    api = LocalAPI(port)
    started = time.perf_counter()
    process = subprocess.Popen(
        command,
        env=server_env(server, hub),
        start_new_session=True,
        stdin=subprocess.DEVNULL,
        stdout=sys.stderr,
        stderr=sys.stderr,
    )
    try:
        wait_ready(api, process, started + timeout)
        report = measure(api, model, server, installed, started, time.perf_counter())
    finally:
        stop_server(process)
    return {"server": server, "model": model, "revision": revision, "engine_args": ENGINE_ARGS, **report}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--model", required=True)
    parser.add_argument("--revision", required=True)
    parser.add_argument("--server", choices=("python", "rust"), required=True)
    parser.add_argument("--port", type=int, default=11436)
    parser.add_argument("--startup-timeout", type=int, default=210)
    args = parser.parse_args()
    try:
        result = run(args.model, args.revision, args.server, args.port, args.startup_timeout)
    except (OSError, ValueError, KeyError, TypeError, ImportError) as exc:
        parser.exit(1, f"Comparison failed: {exc}\n")
    print(json.dumps(result, indent=2))


if __name__ == "__main__":
    main()
