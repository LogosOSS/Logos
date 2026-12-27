import io
import json
import os
import sys
import tempfile
import unittest
from email.message import Message
from pathlib import Path
from unittest.mock import Mock, patch

BENCH = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(BENCH))

import compare_text_servers as bench  # noqa: E402

MODEL = "fixture/text"
REVISION = "a" * 40
VERSION = "0.36.0"
VERSION_INFO = {"version": VERSION, "rust_frontend_version": VERSION}


def response(data, content_type="application/json"):
    result = io.BytesIO(data)
    result.headers = Message()
    result.headers["Content-Type"] = content_type
    result.status = 200
    return result


class FixtureAPI(bench.LocalAPI):
    def __init__(self):
        self.events = []
        self.asleep = False
        self.version = VERSION_INFO
        self.content = "x"
        self.text = "x"
        self.usage = 8
        self.finish = "length"
        self.done = True
        self.model = MODEL

    def open(self, path, payload=None, timeout=0):
        self.events.append(path)
        if path == "/is_sleeping":
            value = {"is_sleeping": self.asleep}
        elif path == "/version":
            value = self.version
        elif path.startswith("/sleep?"):
            self.asleep = True
            value = {}
        elif path == "/wake_up":
            self.asleep = False
            value = {}
        elif path in ("/reset_mm_cache", "/health"):
            value = {}
        elif path == "/v1/completions":
            value = {"model": self.model, "choices": [{"text": self.text}], "usage": {"completion_tokens": 1}}
        elif path == "/v1/chat/completions":
            if self.asleep:
                raise AssertionError("Inferred while sleeping")
            chunks = [
                {"choices": [{"delta": {"role": "assistant"}}]},
                {"choices": [{"delta": {"content": self.content}}]},
                {"choices": [{"delta": {}, "finish_reason": self.finish}]},
                {"choices": [], "usage": {"completion_tokens": self.usage}},
            ]
            lines = [b"data: " + json.dumps(dict(model=self.model, **chunk)).encode() for chunk in chunks]
            if self.done:
                lines.append(b"data: [DONE]")
            return response(b"\n\n".join(lines), "text/event-stream")
        else:
            raise AssertionError(path)
        return response(json.dumps(value).encode())


class TextServerTests(unittest.TestCase):
    def test_server_identity(self):
        bench.check_version(VERSION_INFO, "rust", VERSION)
        bench.check_version({"version": VERSION}, "python", VERSION)
        for server, info in [
            ("rust", {"version": VERSION}),
            ("rust", dict(VERSION_INFO, rust_frontend_version="other")),
            ("rust", dict(VERSION_INFO, version="other")),
            ("python", VERSION_INFO),
        ]:
            with self.subTest(server=server, info=info), self.assertRaises(ValueError):
                bench.check_version(info, server, VERSION)

    def test_measures_separate_samples_and_sleep_cycle_after_one_process_start(self):
        api = FixtureAPI()
        with tempfile.TemporaryDirectory() as home, patch.dict(os.environ, {"HF_HOME": home}):
            snapshot = Path(home, "hub", "models--fixture--text", "snapshots", REVISION)
            snapshot.mkdir(parents=True)
            (snapshot / "config.json").write_text("{}")
            for server in ("rust", "python"):
                api.events.clear()
                api.version = VERSION_INFO if server == "rust" else {"version": VERSION}
                proc = Mock()
                proc.poll.return_value = None
                with (
                    patch.object(bench, "version", return_value=VERSION),
                    patch.object(bench, "LocalAPI", return_value=api),
                    patch.object(bench.socket, "socket"),
                    patch.object(bench.subprocess, "Popen", return_value=proc) as start,
                    patch.object(bench, "stop_server") as stop,
                ):
                    report = bench.run(MODEL, REVISION, server, 11436, 20)
                command = start.call_args.args[0]
                self.assertEqual(start.call_count, 1)
                stop.assert_called_once_with(proc)
                self.assertEqual(command[command.index("--revision") + 1], REVISION)
                self.assertEqual(command[command.index("--tokenizer-revision") + 1], REVISION)
                self.assertEqual(command[command.index("--host") + 1], "127.0.0.1")
                self.assertEqual(command[command.index("--tensor-parallel-size") :], bench.ENGINE_ARGS)
                env = start.call_args.kwargs["env"]
                self.assertEqual(env["HF_HUB_OFFLINE"], "1")
                self.assertEqual(env["VLLM_USE_RUST_FRONTEND"], "1" if server == "rust" else "0")
                self.assertEqual(report["revision"], REVISION)
                self.assertGreaterEqual(
                    report["process_start"]["first_completion_seconds"], report["process_start"]["ready_seconds"]
                )
                for phase in ("warm_before_sleep", "warm_after_wake"):
                    self.assertEqual(len(report[phase]["samples"]), 10)
                    self.assertGreaterEqual(report[phase]["median"]["duration_ms"], report[phase]["median"]["ttft_ms"])
                controls = [p for p in api.events if p not in ("/v1/chat/completions", "/is_sleeping")]
                self.assertEqual(
                    controls,
                    [
                        "/health",
                        "/version",
                        "/v1/completions",
                        "/sleep?level=1",
                        "/wake_up",
                        "/reset_mm_cache",
                        "/v1/completions",
                    ],
                )
                self.assertEqual(api.events.count("/v1/chat/completions"), 22)

    def test_rejects_unverifiable_results(self):
        for attr, value in [
            ("done", False),
            ("usage", 1),
            ("usage", False),
            ("finish", None),
            ("content", None),
            ("model", "different"),
        ]:
            api = FixtureAPI()
            setattr(api, attr, value)
            with self.subTest(attr=attr), self.assertRaises(ValueError):
                bench.chat(api, MODEL)
        api = FixtureAPI()
        api.text = None
        with self.assertRaises(ValueError):
            bench.completion(api, MODEL)
        for body in [True, False]:
            api.json = Mock(return_value=body)
            self.assertIs(api.sleeping(), body)
        for body in [{"is_sleeping": "false"}, 0, {}]:
            api.json = Mock(return_value=body)
            with self.assertRaises(ValueError):
                api.sleeping()

    def test_model_inputs_must_match_local_pinned_snapshot(self):
        with tempfile.TemporaryDirectory() as home, patch.dict(os.environ, {"HF_HOME": home}):
            for model, revision in [(MODEL, "main"), ("../outside", REVISION), (MODEL, REVISION)]:
                with self.subTest(model=model, revision=revision), self.assertRaises(ValueError):
                    bench.check_cached_model(model, revision)

    def test_stops_on_startup_failure(self):
        process = Mock(returncode=1)
        process.poll.return_value = 1
        with self.assertRaisesRegex(ValueError, "exited before readiness"):
            bench.wait_ready(FixtureAPI(), process, bench.time.perf_counter() + 1)

    def test_cleanup_includes_children_after_server_exit(self):
        process = Mock(pid=1991)
        with patch.object(bench.os, "killpg") as kill:
            bench.stop_server(process)
        self.assertEqual(
            [call.args for call in kill.call_args_list],
            [
                (process.pid, bench.signal.SIGTERM),
                (process.pid, bench.signal.SIGKILL),
            ],
        )


if __name__ == "__main__":
    unittest.main()
