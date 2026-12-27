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
MODEL_TIME = "INFO [model_runner.py:473] Model loading took 3.125 GiB memory and 4.500000 seconds"
MX_TRY = "INFO [Worker 0] Trying strategy: instant_tensor"
MX_COMPLETE = "INFO [Worker 0] InstantTensor weight loading complete"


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
            for server, loader in (
                ("baseline", "native"),
                ("rust", "native"),
                ("python", "native"),
                ("python", "modelexpress"),
            ):
                api.events.clear()
                api.version = VERSION_INFO if server == "rust" else {"version": VERSION}
                proc = Mock()
                proc.poll.return_value = None

                def launch(command, *, stdout, **kwargs):
                    lines = [MX_TRY, MX_COMPLETE, MODEL_TIME] if loader == "modelexpress" else [MODEL_TIME]
                    stdout.write("\n".join(lines))
                    return proc

                with (
                    patch.object(bench, "version", side_effect={"vllm": VERSION, "modelexpress": "0.8.0"}.__getitem__),
                    patch.object(bench, "LocalAPI", return_value=api),
                    patch.object(bench.socket, "socket"),
                    patch.object(bench.subprocess, "Popen", side_effect=launch) as start,
                    patch.object(bench, "stop_server") as stop,
                    patch.object(bench.sys, "stderr", new_callable=io.StringIO),
                    patch.dict(
                        os.environ,
                        {
                            "VLLM_USE_RUST_FRONTEND": "1",
                            "MX_MODEL_URI": "s3://unused",
                            "MX_P2P_METADATA": "1",
                            "MX_METADATA_BACKEND": "k8s-service",
                            "MODEL_EXPRESS_URL": "unused",
                            "MX_SERVER_ADDRESS": "unused",
                            "MX_LOAD_PLUGIN": "unused",
                        },
                    ),
                ):
                    args = () if loader == "native" else (loader,)
                    report = bench.run(MODEL, REVISION, server, 11436, 20, *args)
                command = start.call_args.args[0]
                self.assertEqual(start.call_count, 1)
                stop.assert_called_once_with(proc)
                self.assertEqual(command[command.index("--revision") + 1], REVISION)
                self.assertEqual(command[command.index("--tokenizer-revision") + 1], REVISION)
                self.assertEqual(command[command.index("--host") + 1], "127.0.0.1")
                flags = command[command.index("--tensor-parallel-size") :]
                self.assertEqual("--language-model-only" in flags, server == "rust")
                self.assertEqual([arg for arg in flags if arg != "--language-model-only"], bench.ENGINE_ARGS)
                env = start.call_args.kwargs["env"]
                self.assertEqual(env["HF_HUB_OFFLINE"], "1")
                self.assertEqual(env["VLLM_PLUGINS"], "modelexpress" if loader == "modelexpress" else "")
                for key in (
                    "MX_MODEL_URI",
                    "MX_METADATA_BACKEND",
                    "MODEL_EXPRESS_URL",
                    "MX_SERVER_ADDRESS",
                    "MX_LOAD_PLUGIN",
                ):
                    self.assertNotIn(key, env)
                self.assertEqual(report["loader"], loader)
                self.assertEqual(report["process_start"]["model_loading_seconds"], 4.5)
                self.assertEqual(command[command.index("--load-format") :], report["engine_args"])
                if loader == "modelexpress":
                    self.assertEqual(env["MX_P2P_METADATA"], "0")
                    self.assertEqual(env["MX_INSTANT_TENSOR"], "1")
                    self.assertEqual(
                        report["modelexpress"], {"version": "0.8.0", "verified_strategy": "instant_tensor"}
                    )
                    self.assertEqual(report["engine_args"][1], "modelexpress")
                else:
                    self.assertNotIn("MX_P2P_METADATA", env)
                    self.assertNotIn("modelexpress", report)
                    self.assertEqual(report["engine_args"][1], "auto")
                self.assertEqual(env.get("VLLM_USE_RUST_FRONTEND"), {"rust": "1", "python": "0"}.get(server))
                self.assertEqual(env["VLLM_MEDIA_URL_ALLOW_REDIRECTS"], "1" if server == "rust" else "0")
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

    def test_requires_logged_model_load_and_positive_rank_zero_instanttensor_strategy(self):
        for lines in (
            [],
            [MX_TRY, MX_COMPLETE],
            [MODEL_TIME],
            [MX_COMPLETE, MODEL_TIME],
            [MX_TRY, MODEL_TIME, MX_COMPLETE],
            [MX_COMPLETE, MX_TRY, MODEL_TIME],
            [MX_TRY.replace("Worker 0", "Worker 1"), MX_COMPLETE, MODEL_TIME],
            [MX_TRY, MX_COMPLETE.replace("Worker 0", "Worker 1"), MODEL_TIME],
            [MX_TRY, "[Worker 0] Trying strategy: default", MX_COMPLETE, MODEL_TIME],
            [MX_TRY, MX_COMPLETE, MODEL_TIME, "[Worker 0] Trying strategy: server-cache"],
            [
                MX_TRY,
                MX_COMPLETE,
                "[Worker 0] Strategy instant_tensor raised unexpected error, trying next: error",
                MODEL_TIME,
            ],
            [MX_TRY, MX_COMPLETE, MODEL_TIME, "[Worker 0] Strategy instant_tensor failed, trying next: error"],
            [MX_TRY, MX_COMPLETE, "[Worker 0] InstantTensor iterator setup failed, falling through: error", MODEL_TIME],
        ):
            with self.subTest(lines=lines), self.assertRaises(ValueError):
                bench.check_load_log(io.StringIO("\n".join(lines)), "modelexpress")
        with self.assertRaisesRegex(ValueError, "model loading time"):
            bench.check_load_log(io.StringIO("ready"), "native")

    def test_rejects_rust_or_incorrect_model_express_version_before_start(self):
        with (
            patch.object(bench.subprocess, "Popen") as start,
            patch.object(bench, "version", return_value="0.8.1") as ver,
        ):
            with self.assertRaisesRegex(ValueError, "server python"):
                bench.run(MODEL, REVISION, "rust", 11436, 20, "modelexpress")
            ver.assert_not_called()
            with self.assertRaisesRegex(ValueError, "modelexpress==0.8.0"):
                bench.run(MODEL, REVISION, "python", 11436, 20, "modelexpress")
            ver.assert_called_once_with("modelexpress")
            start.assert_not_called()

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
