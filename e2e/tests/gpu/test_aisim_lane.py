"""Drive the performance lane through its real subprocess and HTTP interfaces."""

import json
import socket
import sys
import threading
import tomllib
from http.server import ThreadingHTTPServer
from pathlib import Path

import httpx
import pytest
from harness.gpusim.aisim import AisimLane, LaneUnavailable
from harness.gpusim.performance import DEFAULT_PROFILE, PerformanceTiming, load_timing_profile
from harness.gpusim.scenario import VllmScript
from harness.gpusim.server import Handler, Lane


@pytest.fixture
def engine_command(tmp_path, monkeypatch):
    manifest = Path(__file__).resolve().parents[3] / "benchmarks" / "aisim" / "Cargo.toml"
    version = tomllib.loads(manifest.read_text())["dependencies"]["aisim-core"].removeprefix("=")
    ready = json.dumps({"ready": True, "engine": "aisim-core", "version": version})

    def install(body):
        path = tmp_path / "engine"
        path.write_text(f"#!{sys.executable}\nimport json, sys\nready = {ready!r}\n" + body)
        path.chmod(0o700)
        monkeypatch.setenv("LOGOS_SIM_AISIM_BIN", str(path))

    return install


def test_http_token_groups_usage_scheduler_metrics_and_eof(engine_command, monkeypatch, tmp_path):
    captured = tmp_path / "config.json"
    engine_command(f"open({str(captured)!r}, 'w').write(input())\n" """
print(ready, flush=True)
for line in sys.stdin:
    command = json.loads(line)
    count = command['output_tokens']
    if count == 99:
        break
    for new_tokens, done in [(1, False), (count-1, True)]:
        print(json.dumps({'running': int(not done), 'waiting': 0, 'gpu_cache_usage_perc': 0.25,
                          'outputs': [{'id': command['id'], 'tokens': new_tokens, 'finished': done,
                                       'rejected': False}]}), flush=True)
""")
    monkeypatch.setenv("LOGOS_SIM_TIMING_PROFILE", str(DEFAULT_PROFILE))
    monkeypatch.setenv("LOGOS_SIM_TIME_FACTOR", "10")
    model, rates = next(iter(load_timing_profile()["models"].items()))
    lane = Lane(model, VllmScript(), 0)
    lane.timing = PerformanceTiming(
        model, max_model_len=257, max_num_seqs=24, max_num_batched_tokens=128, block_size=16
    )
    lane.timing.ready_recorded = True
    assert json.loads(captured.read_text()) == {
        "prefill_tokens_s": rates["prefill_tokens_s"],
        "decode_tokens_s": rates["decode_tokens_s"],
        "concurrency_slowdown": rates["concurrency_slowdown"],
        "time_factor": 10,
        "max_model_len": 257,
        "max_num_seqs": 8,
        "max_num_batched_tokens": 128,
        "block_size": 16,
        "num_gpu_blocks": 17,
    }
    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    server.lane = lane
    thread = threading.Thread(target=server.serve_forever)
    thread.start()
    try:
        with httpx.Client(base_url=f"http://127.0.0.1:{server.server_port}") as client:
            response = client.post("/v1/completions", json={"prompt": "synthetic input", "max_tokens": 6})
            assert response.json()["usage"]["completion_tokens"] == 6
            assert response.json()["usage"]["prompt_tokens"] == 2
            response = client.post(
                "/v1/chat/completions",
                json={
                    "messages": [{"content": "synthetic input"}],
                    "max_tokens": 17,
                    "stream": True,
                },
            )
            assert response.status_code == 200
            assert response.headers["content-type"] == "text/event-stream"
            lines = [line.removeprefix("data: ") for line in response.iter_lines() if line.startswith("data: ")]
            assert lines[-1] == "[DONE]"
            first, rest, stop = map(json.loads, lines[:-1])
            assert first["choices"][0]["delta"] == {"role": "assistant", "content": "token"}
            assert len(rest["choices"][0]["delta"]["content"].split()) == 16
            assert stop["choices"][0]["finish_reason"] == "stop"
            assert stop["usage"] == {"prompt_tokens": 2, "completion_tokens": 17, "total_tokens": 19}
            metrics = client.get("/metrics").text
            label = f'{{model_name="{model}"}}'
            assert f"vllm:gpu_cache_usage_perc{label} 0.25" in metrics
            assert f"vllm:generation_tokens_total{label} 23" in metrics
            assert f"vllm:time_to_first_token_seconds_count{label} 2" in metrics
            assert client.post("/v1/completions", json={"max_tokens": 999}).status_code == 400
            assert client.post("/v1/completions", json={"max_tokens": 99}).status_code == 503
            assert client.get("/health").status_code == 503
            assert client.get("/metrics").status_code == 503
    finally:
        server.shutdown()
        thread.join()
        server.server_close()
        lane.timing.engine.close()


def test_shutdown_and_cancellation_reach_the_worker(engine_command):
    engine_command("""
input()
print(ready, flush=True)
active, abandoned, cancel = (json.loads(input()) for _ in range(3))
assert cancel == {'cancel': abandoned['id']}
print(json.dumps({'running': 1, 'waiting': 0, 'gpu_cache_usage_perc': 0.5,
                  'outputs': [{'id': active['id'], 'tokens': 1, 'finished': False, 'rejected': False}]}), flush=True)
for line in sys.stdin:
    pass
""")
    lane = AisimLane({})
    try:
        _, active = lane.submit(1, 2)
        connection, peer = socket.socketpair()
        with connection:
            peer.close()
            with pytest.raises(ConnectionResetError):
                list(lane.generate(1, 2, connection))
        assert active.get(timeout=2)["tokens"] == 1
        assert lane.stats == (1, 0, 0.5)
    finally:
        lane.close()
    assert isinstance(active.get(timeout=2), LaneUnavailable)
    assert lane.process.poll() is not None


def test_startup_error_does_not_make_a_healthy_lane(engine_command):
    engine_command("input()\nprint('{}', flush=True)\n")
    with pytest.raises(LaneUnavailable, match="failed to start"):
        AisimLane({})
