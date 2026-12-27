"""Exercise the Go gateway with the frozen protocol vectors.

Run with Python, pytest and Go on PATH.
Tests and temporary binaries run on the host without provider credentials or containers.
Use --coverprofile FILE to record Go statements exercised by the test vectors. CI
can supply an instrumented binary built with go test -covermode=atomic -c via --binary.
"""

import argparse
import functools
import json
import os
import subprocess
import tempfile
from pathlib import Path

import pytest

REPO = Path(__file__).resolve().parents[2]
CONVERSIONS = (
    "to_chat_completions",
    "to_messages",
    "to_responses",
    "from_chat_completion",
    "from_message",
    "from_response",
)
STREAMS = ("ChatCompletionsStreamTranslator", "MessagesStreamTranslator", "ResponsesStreamTranslator")


class GoStream:
    def __init__(self, model_name=None):
        self.model = model_name or ""
        self.received = b""
        self.offset = 0
        self.failed = ""

    def feed(self, chunk):
        if self.failed:
            return []
        self.received += chunk.encode() if isinstance(chunk, str) else chunk
        return self.emit(False)

    def finish(self):
        return [] if self.failed else self.emit(True)

    def error(self, message):
        self.failed = message
        return self.emit(False)

    def emit(self, final):
        # Re-run the prefix through the native translator, returning the newly emitted bytes.
        # Keep an incomplete UTF-8 sequence or frame until the following chunk is available.
        raw = self.received
        if not final:
            raw = raw[: raw.rfind(b"\n\n") + 2] if b"\n\n" in raw else b""
        result = self.query(
            Operation=self.name, Model=self.model, Stream=raw.decode(), Final=final, Failure=self.failed
        ).encode()
        appended = result[self.offset :]
        self.offset = len(result)
        return [appended] if appended else []


class Dialects:
    def __init__(self, bridge):
        self.bridge = bridge
        for name in CONVERSIONS:
            setattr(self, name, functools.partial(self.convert, name))
        for name in STREAMS:
            setattr(self, name, type(name, (GoStream,), {"name": name, "query": staticmethod(self.query)}))

    @pytest.fixture
    def gateway(self):
        return self

    def query(self, **request):
        self.bridge.stdin.write(json.dumps(request) + "\n")
        self.bridge.stdin.flush()
        return json.loads(self.bridge.stdout.readline())

    def convert(self, name, body, model_name=None, endpoint_url=None):
        return self.query(Operation=name, Input=body, Model=model_name or "", Endpoint=endpoint_url or "")

    def search_history(self, messages):
        return self.query(Operation="search_history", Input={"messages": messages})

    def search_events(self, message):
        return [self.query(Operation="search_stream_rest", Input=message).encode()]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, help="use this Go test binary instead of compiling one")
    parser.add_argument("--coverprofile", type=Path, help="write a standard Go statement coverage profile")
    args = parser.parse_args()
    with tempfile.TemporaryDirectory() as temp:
        binary = args.binary.resolve() if args.binary else Path(temp) / "dialects"
        if not args.binary:
            flags = ["-covermode=atomic"] if args.coverprofile else []
            subprocess.run(
                ["go", "test", "-mod=readonly", *flags, "-c", "-o", binary, "."], cwd=REPO / "logos-gateway", check=True
            )
        command = [binary, "-test.run=^TestDialectCompatibilityBridge$"]
        if args.coverprofile:
            command.append(f"-test.coverprofile={args.coverprofile.resolve()}")
        with subprocess.Popen(
            command,
            env={**os.environ, "LOGOS_DIALECT_TEST_BRIDGE": "1"},
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            text=True,
        ) as bridge:
            try:
                suite = Path(__file__).with_name("dialects")
                tests = [
                    str(suite / f"{name}.py")
                    for name in ("messages_api", "chat_completions", "responses_api", "server_web_search")
                ]
                result = pytest.main(["--noconftest", "-q", *tests], plugins=[Dialects(bridge)])
            finally:
                bridge.stdin.close()
                # Go flushes its counters at test exit. Drain the summary before waiting
                # so a failed write or an incompatible test binary fails this command too.
                summary = bridge.stdout.read()
                if bridge.wait() != 0:
                    raise RuntimeError(f"Go dialect tests failed: {summary}")
            return result


if __name__ == "__main__":
    raise SystemExit(main())
