"""One persistent AISim scheduler per performance lane, multiplexed over JSON lines."""

from __future__ import annotations

import json
import os
import queue
import select
import socket
import subprocess
import threading
from collections.abc import Iterator
from contextlib import suppress

AISIM_VERSION = "0.15.0"


class LaneUnavailable(RuntimeError):
    """The lane cannot produce authoritative engine results."""


class RequestRejected(ValueError):
    """The engine declined this request."""


class AisimLane:
    def __init__(self, config: dict[str, int | float]):
        self.process = subprocess.Popen(
            [os.environ.get("LOGOS_SIM_AISIM_BIN", "/usr/local/bin/logos-aisim-lane")],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            text=True,
            encoding="utf-8",
            bufsize=1,
        )
        self._lock = threading.Lock()
        self._write_lock = threading.Lock()
        self._started = threading.Event()
        self._failure: LaneUnavailable | None = None
        self._next_id = 1
        self._pending: dict[int, queue.Queue] = {}
        self._stats = (0, 0, 0.0)
        self._reader = threading.Thread(target=self._read, name="aisim-output", daemon=True)
        self._reader.start()
        try:
            self._send(config)
            if not self._started.wait(10) or not self.healthy:
                raise LaneUnavailable(f"AISim failed to start: {self._failure or 'ready timeout'}")
        except BaseException:
            self.close()
            raise

    @property
    def healthy(self) -> bool:
        with self._lock:
            return self._failure is None and self.process.poll() is None

    @property
    def stats(self) -> tuple[int, int, float]:
        with self._lock:
            return self._stats

    def _send(self, message: dict) -> None:
        try:
            with self._write_lock:
                self.process.stdin.write(json.dumps(message, allow_nan=False) + "\n")
                self.process.stdin.flush()
        except (OSError, ValueError) as exc:
            self._fail(f"AISim input closed: {exc}")
            raise LaneUnavailable("AISim input closed") from exc

    def _fail(self, message: str) -> None:
        with self._lock:
            if self._failure is None:
                self._failure = LaneUnavailable(message)
                self._stats = (0, 0, 0.0)
                for responses in self._pending.values():
                    responses.put(self._failure)
                self._pending.clear()
        self._started.set()

    def _read(self) -> None:
        try:
            ready = json.loads(self.process.stdout.readline())
            if not isinstance(ready, dict) or ready.get("ready") is not True:
                raise ValueError("unexpected startup frame")
            self.identity = {"engine": ready.get("engine"), "version": ready.get("version")}
            if self.identity != {"engine": "aisim-core", "version": AISIM_VERSION}:
                raise ValueError("unexpected AISim engine or version")
            self._started.set()
            for line in self.process.stdout:
                frame = json.loads(line)
                stats = (frame["running"], frame["waiting"], frame["gpu_cache_usage_perc"])
                if any(type(n) is not int or n < 0 for n in stats[:2]) or not 0 <= stats[2] <= 1:
                    raise ValueError("invalid scheduler metrics")
                with self._lock:
                    self._stats = stats
                    for output in frame["outputs"]:
                        request_id, tokens = output["id"], output["tokens"]
                        if (
                            type(request_id) is not int
                            or type(tokens) is not int
                            or tokens < 0
                            or type(output["finished"]) is not bool
                            or type(output["rejected"]) is not bool
                        ):
                            raise ValueError("invalid request output")
                        responses = self._pending.get(request_id)
                        if responses is not None:
                            responses.put(output)
                            if output["finished"] or output["rejected"]:
                                del self._pending[request_id]
            self._fail("AISim output closed")
        except (KeyError, OSError, TypeError, ValueError) as exc:
            self._fail(f"Invalid AISim output: {exc}")
            if self.process.poll() is None:
                self.process.terminate()

    def submit(self, prompt: int, tokens: int) -> tuple[int, queue.Queue]:
        responses = queue.Queue()
        with self._lock:
            if self._failure is not None:
                raise LaneUnavailable(str(self._failure))
            request_id = self._next_id
            self._next_id += 1
            self._pending[request_id] = responses
        self._send({"id": request_id, "prompt_tokens": prompt, "output_tokens": tokens})
        return request_id, responses

    def generate(self, prompt: int, tokens: int, connection: socket.socket) -> Iterator[int]:
        request_id, frames = self.submit(prompt, tokens)
        emitted = 0
        try:
            while True:
                try:
                    output = frames.get(timeout=0.25)
                except queue.Empty:
                    # An HTTP client may disconnect while waiting for prefill or a scheduling slot.
                    if select.select([connection], [], [], 0)[0] and not connection.recv(1, socket.MSG_PEEK):
                        raise ConnectionResetError("Request disconnected")
                    continue
                if isinstance(output, LaneUnavailable):
                    raise output
                if output["rejected"]:
                    raise RequestRejected("Request exceeds AISim lane capacity")
                count = output["tokens"]
                emitted += count
                if emitted > tokens or (output["finished"] and emitted != tokens):
                    raise LaneUnavailable("AISim returned an incomplete or oversized completion")
                if count:
                    yield count
                if output["finished"]:
                    return
        finally:
            self.cancel(request_id)

    def cancel(self, request_id: int) -> None:
        with self._lock:
            if self._pending.pop(request_id, None) is None:
                return
        try:
            self._send({"cancel": request_id})
        except LaneUnavailable:
            pass

    def close(self) -> None:
        self._fail("AISim lane stopped")
        if self.process.poll() is None:
            self.process.terminate()
            try:
                self.process.wait(timeout=2)
            except subprocess.TimeoutExpired:
                self.process.kill()
                self.process.wait()
        self._reader.join()
        with suppress(BrokenPipeError):
            self.process.stdin.close()
        self.process.stdout.close()
