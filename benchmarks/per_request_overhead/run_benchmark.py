"""Director of the per-request overhead benchmark (the benchmark).

Process layout (all on 127.0.0.1):

  postgres:17            pre-existing Docker container (Liquibase migration
                         + seed.sql must have been applied first)
  mock lane              uvicorn mock_lane:app on LOGOS_BENCH_LANE_PORT
  worker under test      Go release executable with simulated NVIDIA hardware
                         and one static lane. The Python reference uses a fake
                         process handle for the same HTTP engine.
  orchestrator           uvicorn logos.main:app on LOGOS_BENCH_PORT

Protocol:
  1. wait until /internal/provider_status reports the provider connected
  2. warmup: WARMUP Logos-path requests (not measured)
  3. BLOCKS x ( SAMPLES_LOGOS measured Logos requests, each followed by the
     perf-trace fetch, plus SAMPLES_DIRECT measured direct-baseline requests)
     — interleaved *within* each block (Bresenham ratio distribution) so
     common-mode runner drift hits both series at the same moments and
     cancels in the pooled median
  4. report: overhead = median(Logos) - median(direct), phase table, verdict

Environment (all optional, defaults in parentheses):
  LOGOS_BENCH_DB_URL          (postgresql://postgres:root@127.0.0.1:5433/logosdb)
  LOGOS_BENCH_PORT            (8090)  orchestrator HTTP port
  LOGOS_BENCH_LANE_PORT       (11436) mock lane port
  LOGOS_BENCH_WORKER_BIN      production Linux worker executable
  LOGOS_BENCH_WORKER_IMAGE    nodesim image providing simulated NVIDIA tools
  LOGOS_BENCH_MODEL           (bench-local-model)
  LOGOS_BENCH_SHARED_KEY      (lg-worker-shared-0000)
  LOGOS_BENCH_API_KEY         (lg-bench-0000)
  LOGOS_BENCH_INTERNAL_SECRET (bench-internal-secret)
  LOGOS_BENCH_WARMUP          (50)
  LOGOS_BENCH_SAMPLES_LOGOS   (100)
  LOGOS_BENCH_SAMPLES_DIRECT  (50)
  LOGOS_BENCH_BLOCKS          (4)
  LOGOS_BENCH_OUTPUT          (benchmarks/per_request_overhead/reports)
  LOGOS_BENCH_NO_PERF_TRACE   (set to "1" to disable perf tracing)
  LOGOS_BENCH_STREAM          (set to "1" to measure streaming time-to-first
                               content chunk instead of non-streaming e2e)
  LOGOS_BENCH_IS_SLEEPING_DELAY_MS
                              (artificial /is_sleeping latency on the mock
                               lane; with LOGOS_LANE_STATUS_TTL_S=0 this proves
                               acquire does not await the sleep probe — issue #165)
  LOGOS_LANE_STATUS_TTL_S     (forwarded to the worker; 0 forces a status rebuild
                               on every acquire so the sleep-probe regression is
                               deterministic)
  LOGOS_BENCH_WORKER_PYTHON   (auto: <orchestrator>/.venv-worker/bin/python if
                               it exists, else the orchestrator interpreter)
  HF_HOME / HF_HUB_OFFLINE    (inherited; see CI workflow for the HF cache)
"""

from __future__ import annotations

import os
import signal
import subprocess
import sys
import time
from pathlib import Path
from typing import Any, Dict, List, Optional

import httpx

_HERE = Path(__file__).resolve().parent
_ORCH = _HERE.parents[1] / "logos-orchestrator"  # .../logos/logos-orchestrator

sys.path.insert(0, str(_HERE))

from native_worker import native_command  # noqa: E402
from report import FAIL_NS, GOAL_NS, P95_GOAL_NS, overall_verdict, write_reports  # noqa: E402
from stats import merge_phase_totals, overhead_ns, summarize  # noqa: E402


def _env(name: str, default: str) -> str:
    return os.environ.get(name, default)


def _env_int(name: str, default: int) -> int:
    return int(_env(name, str(default)))


class _Proc:
    """A supervised subprocess with a short log tail on failure."""

    def __init__(self, name: str, argv: List[str], env: Dict[str, str], cwd: str, log: Path) -> None:
        self.name = name
        self.log = log
        self.proc = subprocess.Popen(
            argv,
            env=env,
            cwd=cwd,
            stdout=open(log, "ab"),
            stderr=subprocess.STDOUT,
            start_new_session=True,
        )

    def alive(self) -> bool:
        return self.proc.poll() is None

    def stop(self) -> None:
        if not self.alive():
            return
        try:
            os.killpg(os.getpgid(self.proc.pid), signal.SIGTERM)
        except (ProcessLookupError, PermissionError):
            return
        try:
            self.proc.wait(timeout=10)
        except subprocess.TimeoutExpired:
            try:
                os.killpg(os.getpgid(self.proc.pid), signal.SIGKILL)
            except (ProcessLookupError, PermissionError):
                pass

    def tail(self, lines: int = 40) -> str:
        try:
            content = self.log.read_text(errors="replace").splitlines()
            return "\n".join(content[-lines:])
        except OSError:
            return "<no log>"


def _wait_http(client: httpx.Client, url: str, what: str, timeout_s: float, proc: _Proc) -> None:
    deadline = time.monotonic() + timeout_s
    last_err = ""
    while time.monotonic() < deadline:
        if not proc.alive():
            raise RuntimeError(f"{proc.name} exited during startup: {proc.tail()}")
        try:
            client.get(url, timeout=5.0)
            print(f"  [{what}] up")
            return
        except Exception as exc:  # noqa: BLE001
            last_err = str(exc)
            time.sleep(1.0)
    raise RuntimeError(f"{what} did not come up within {timeout_s:.0f}s (last: {last_err})")


def _wait_worker_connected(
    client: httpx.Client, orch: str, secret: str, provider_id: int, proc: _Proc, timeout_s: float = 180.0
) -> None:
    """Poll /internal/provider_status until the bench worker is connected."""
    headers = {"Authorization": f"Bearer {secret}"}
    deadline = time.monotonic() + timeout_s
    while time.monotonic() < deadline:
        if not proc.alive():
            raise RuntimeError(f"{proc.name} exited before registration: {proc.tail()}")
        try:
            resp = client.get(f"{orch}/internal/provider_status", headers=headers, timeout=5.0)
            if resp.status_code == 200:
                for provider in resp.json().get("providers", []):
                    if int(provider.get("provider_id", 0)) == provider_id and provider.get("connected"):
                        print(f"  [worker] connected (worker_id={provider.get('name')})")
                        return
        except Exception:  # noqa: BLE001
            pass
        time.sleep(1.0)
    raise RuntimeError(f"worker never connected to the orchestrator within {timeout_s:.0f}s")


def _bench_payload(model: str, *, stream: bool) -> Dict[str, Any]:
    payload: Dict[str, Any] = {
        "model": model,
        "messages": [{"role": "user", "content": "Benchmark probe: reply with a short fixed answer."}],
        "stream": stream,
    }
    if stream:
        # Ask the upstream for a terminal usage frame so Logos' streamer can
        # finish cleanly the same way production clients do.
        payload["stream_options"] = {"include_usage": True}
    return payload


def _sse_content_ttft_ns(resp: httpx.Response, t0_ns: int) -> int:
    """Stamp TTFT on the first SSE content delta; ignore comments and reject errors.

    Keepalive commits headers early and may emit ``: logos-schedule`` /
    ``: keepalive`` before the worker acquire runs. Timing the first body
    byte would therefore miss a reintroduced ``/is_sleeping`` wait on acquire
    (issue #165). Only a non-empty ``choices[].delta.content`` counts.
    """
    import json as _json

    buf = bytearray()
    first_ns: Optional[int] = None
    saw_content = False
    saw_error = False
    for chunk in resp.iter_bytes():
        if not chunk:
            continue
        buf.extend(chunk)
        while True:
            end = buf.find(b"\n\n")
            if end < 0:
                break
            raw_event = bytes(buf[:end])
            del buf[: end + 2]
            # Normalise CRLF event framing from some proxies.
            event = raw_event.replace(b"\r\n", b"\n").replace(b"\r", b"\n")
            if not event.strip():
                continue
            # SSE comments (keepalive / logos-schedule) — never content.
            if event.lstrip().startswith(b":"):
                continue
            for line in event.split(b"\n"):
                if not line.startswith(b"data:"):
                    continue
                payload = line[5:].lstrip()
                if payload == b"[DONE]":
                    continue
                try:
                    obj = _json.loads(payload)
                except _json.JSONDecodeError:
                    continue
                if not isinstance(obj, dict):
                    continue
                if obj.get("error") is not None:
                    saw_error = True
                    continue
                for choice in obj.get("choices") or []:
                    if not isinstance(choice, dict):
                        continue
                    delta = choice.get("delta") or {}
                    content = delta.get("content") if isinstance(delta, dict) else None
                    if content:
                        if first_ns is None:
                            first_ns = time.perf_counter_ns() - t0_ns
                        saw_content = True
    if saw_error:
        raise RuntimeError("streaming response contained an error event")
    if not saw_content or first_ns is None:
        raise RuntimeError("streaming response produced no content delta")
    return first_ns


def run() -> int:
    db_url = _env("LOGOS_BENCH_DB_URL", "postgresql://postgres:root@127.0.0.1:5433/logosdb")
    orch_port = _env_int("LOGOS_BENCH_PORT", 8090)
    lane_port = _env_int("LOGOS_BENCH_LANE_PORT", 11436)
    model = _env("LOGOS_BENCH_MODEL", "bench-local-model")
    shared_key = _env("LOGOS_BENCH_SHARED_KEY", "lg-worker-shared-0000")
    api_key = _env("LOGOS_BENCH_API_KEY", "lg-bench-0000")
    secret = _env("LOGOS_BENCH_INTERNAL_SECRET", "bench-internal-secret")
    warmup = _env_int("LOGOS_BENCH_WARMUP", 50)
    samples_logos = _env_int("LOGOS_BENCH_SAMPLES_LOGOS", 100)
    samples_direct = _env_int("LOGOS_BENCH_SAMPLES_DIRECT", 50)
    blocks = _env_int("LOGOS_BENCH_BLOCKS", 4)
    for _env_name, _value in (
        ("LOGOS_BENCH_SAMPLES_LOGOS", samples_logos),
        ("LOGOS_BENCH_SAMPLES_DIRECT", samples_direct),
        ("LOGOS_BENCH_BLOCKS", blocks),
    ):
        if _value <= 0:
            # Zero/negative counts would yield empty sample sets and a
            # KeyError deep in the stats code — fail fast instead.
            raise RuntimeError(f"{_env_name} must be > 0, got {_value}")
    out_dir = Path(_env("LOGOS_BENCH_OUTPUT", str(_HERE / "reports")))
    perf_enabled = _env("LOGOS_BENCH_NO_PERF_TRACE", "0") != "1"
    stream = _env("LOGOS_BENCH_STREAM", "0") == "1"
    try:
        is_sleeping_delay_ms = max(0, int(float(_env("LOGOS_BENCH_IS_SLEEPING_DELAY_MS", "0") or "0")))
    except (TypeError, ValueError):
        is_sleeping_delay_ms = 0
    lane_status_ttl_s = _env("LOGOS_LANE_STATUS_TTL_S", "1.0")

    python = sys.executable or "python3"
    venv_python = _ORCH / ".venv" / "bin" / "python"
    if venv_python.exists():
        python = str(venv_python)

    # The legacy worker runs in its own venv (.venv-worker next to the
    # orchestrator's) so its pinned dependencies from
    # logos-workernode/requirements.txt cannot replace the orchestrator's
    # locked versions in the shared environment. Falls back to the
    # orchestrator interpreter when no worker venv is present.
    worker_python = _env("LOGOS_BENCH_WORKER_PYTHON", "")
    if not worker_python:
        worker_venv_python = _ORCH / ".venv-worker" / "bin" / "python"
        worker_python = str(worker_venv_python) if worker_venv_python.exists() else python
    native_image = _env("LOGOS_BENCH_WORKER_IMAGE", "")
    native_binary = _env("LOGOS_BENCH_WORKER_BIN", "")
    if not native_binary and worker_python == python:
        print("  [worker] no .venv-worker present — sharing the orchestrator interpreter")

    orch = f"http://127.0.0.1:{orch_port}"
    lane = f"http://127.0.0.1:{lane_port}"

    work_dir = out_dir / "run"
    work_dir.mkdir(parents=True, exist_ok=True)
    for log_name in ("mock_lane", "worker", "orchestrator"):
        (work_dir / f"{log_name}.log").write_text("")

    base_env = dict(os.environ)
    base_env.update(
        {
            "PYTHONUNBUFFERED": "1",
            "LOGOS_BENCH_MODEL": model,
            "LOGOS_BENCH_SHARED_KEY": shared_key,
            "LOGOS_BENCH_LANE_PORT": str(lane_port),
            "LOGOS_BENCH_ORCHESTRATOR_URL": orch,
            "LOGOS_BENCH_IS_SLEEPING_DELAY_MS": str(is_sleeping_delay_ms),
            "LOGOS_LANE_STATUS_TTL_S": lane_status_ttl_s,
            "LOGOS_WORKER_PERF_TRACE": "1" if perf_enabled else "0",
            "HF_HUB_OFFLINE": os.environ.get("HF_HUB_OFFLINE", ""),
        }
    )

    native_name = f"logos-overhead-worker-{os.getpid()}"
    procs: List[_Proc] = []
    result: Optional[Dict[str, Any]] = None
    try:
        if native_image or native_binary:
            command = native_command(native_image, native_binary, native_name, python, _HERE)
            worker = _Proc("go-worker", command, base_env, str(_HERE), work_dir / "worker.log")
            procs.append(worker)
        else:
            # -- 1. mock lane -----------------------------------------------------
            mock = _Proc(
                "mock-lane",
                [
                    python,
                    "-m",
                    "uvicorn",
                    "mock_lane:app",
                    "--app-dir",
                    str(_HERE),
                    "--host",
                    "127.0.0.1",
                    "--port",
                    str(lane_port),
                    "--no-access-log",
                    "--log-level",
                    "warning",
                ],
                base_env,
                str(_HERE),
                work_dir / "mock_lane.log",
            )
            procs.append(mock)
            with httpx.Client() as probe:
                _wait_http(probe, f"{lane}/health", "mock-lane", 60.0, mock)

            # -- 2. worker under test --------------------------------------------
            worker_env = dict(base_env)
            if worker_python != python:
                # Venv layout <venv>/bin/python. Deliberately no resolve(): the
                # bin/python symlink points at the base interpreter, which would
                # land the venv root outside the venv.
                worker_env["VIRTUAL_ENV"] = str(Path(worker_python).parent.parent)
            worker = _Proc(
                "worker",
                [worker_python, str(_HERE / "worker_under_test.py")],
                worker_env,
                str(_HERE),
                work_dir / "worker.log",
            )
            procs.append(worker)

        # -- 3. orchestrator --------------------------------------------------
        orch_env = dict(base_env)
        orch_env.update(
            {
                # src/ holds the non-packaged grpclocal package (same layout as
                # the Dockerfile: generated pb2 files live next to the proto).
                "PYTHONPATH": str(_ORCH / "src") + os.pathsep + orch_env.get("PYTHONPATH", ""),
                "LOGOS_DB_URL": db_url,
                "LOGOS_NODE_DEV_ALLOW_INSECURE_HTTP": "true",
                "LOGOS_PERF_TRACE": "1" if perf_enabled else "0",
                "LOGOS_INTERNAL_SECRET": secret,
                "LOGOS_CAPACITY_PLANNER_ENABLED": "false",
            }
        )
        native_orchestrator = _env("LOGOS_BENCH_ORCHESTRATOR_BIN", "")
        if native_orchestrator:
            orch_env["LOGOS_ORCHESTRATOR_LISTEN"] = f"127.0.0.1:{orch_port}"
            command = [native_orchestrator]
        else:
            command = [
                python,
                "-m",
                "uvicorn",
                "logos.main:app",
                "--host",
                "127.0.0.1",
                "--port",
                str(orch_port),
                "--no-access-log",
                "--log-level",
                "warning",
            ]
        orchestrator = _Proc(
            "orchestrator",
            command,
            orch_env,
            str(_ORCH),
            work_dir / "orchestrator.log",
        )
        procs.append(orchestrator)
        with httpx.Client() as probe:
            _wait_http(probe, f"{orch}/docs", "orchestrator", 300.0, orchestrator)
        with httpx.Client() as probe:
            _wait_worker_connected(probe, orch, secret, provider_id=1, proc=worker)
            if native_image or native_binary:
                _wait_http(probe, f"{lane}/health", "Go-managed mock lane", 90.0, worker)

        # -- 4. measurement ---------------------------------------------------
        payload = _bench_payload(model, stream=stream)
        headers_logos = {"Authorization": f"Bearer {api_key}", "Content-Type": "application/json"}
        headers_trace = {"Authorization": f"Bearer {secret}"}
        metric = "ttft" if stream else "e2e"
        print(
            f"  [config] stream={stream} metric={metric} "
            f"is_sleeping_delay_ms={is_sleeping_delay_ms} lane_status_ttl_s={lane_status_ttl_s}"
        )

        logos_ns: List[int] = []
        direct_ns: List[int] = []
        traces: List[Dict[str, Any]] = []

        def _timed_post(client: httpx.Client, url: str, headers: Dict[str, str]) -> tuple[httpx.Response, int]:
            """Non-streaming: full response latency. Streaming: TTFT to first content delta."""
            if not stream:
                t0 = time.perf_counter_ns()
                resp = client.post(url, headers=headers, json=payload)
                return resp, time.perf_counter_ns() - t0
            t0 = time.perf_counter_ns()
            with client.stream("POST", url, headers=headers, json=payload) as resp:
                if resp.status_code != 200:
                    # Drain/raise with status so callers see the failure.
                    for _ in resp.iter_bytes():
                        pass
                    raise RuntimeError(f"streaming request failed: {resp.status_code}")
                first_ns = _sse_content_ttft_ns(resp, t0)
                status_code = resp.status_code
                response_headers = resp.headers
            stand_in = httpx.Response(status_code, headers=response_headers, request=httpx.Request("POST", url))
            return stand_in, first_ns

        def _do_logos(client: httpx.Client) -> None:
            """One measured Logos-path request + its perf-trace fetch."""
            resp, dt = _timed_post(client, f"{orch}/v1/chat/completions", headers_logos)
            if resp.status_code != 200:
                raise RuntimeError(f"logos request failed: {resp.status_code}")
            logos_ns.append(dt)
            if perf_enabled:
                request_id = resp.headers.get("X-Request-ID", "")
                if request_id:
                    trace_resp = client.get(
                        f"{orch}/internal/perf_trace/{request_id}", headers=headers_trace, timeout=5.0
                    )
                    if trace_resp.status_code == 200:
                        traces.append(trace_resp.json())

        def _do_direct(client: httpx.Client) -> None:
            """One measured direct-baseline request; non-200s are rejected so
            a fast error response cannot skew the baseline median low."""
            resp, dt = _timed_post(client, f"{lane}/v1/chat/completions", {"Content-Type": "application/json"})
            if resp.status_code != 200:
                raise RuntimeError(f"direct baseline request failed: {resp.status_code}")
            direct_ns.append(dt)

        with httpx.Client(timeout=httpx.Timeout(60.0, connect=5.0)) as client:
            # warmup: pools, connection pools, name caches
            for i in range(warmup):
                resp, _ = _timed_post(client, f"{orch}/v1/chat/completions", headers_logos)
                if resp.status_code != 200:
                    raise RuntimeError(f"warmup request {i} failed: {resp.status_code}")
            print(f"  [warmup] {warmup} requests OK")
            client.delete(f"{orch}/internal/perf_trace", headers=headers_trace)  # drop warmup traces
            probe_delay_ms = None
            if is_sleeping_delay_ms:
                # Validate the impairment independently of whether acquire needs a probe.
                started = time.perf_counter_ns()
                reply = client.get(f"{lane}/is_sleeping", timeout=5.0 + is_sleeping_delay_ms / 1000)
                reply.raise_for_status()
                probe_delay_ms = (time.perf_counter_ns() - started) / 1e6
                if probe_delay_ms < is_sleeping_delay_ms or reply.json().get("is_sleeping") is not False:
                    raise RuntimeError(
                        f"Expected a {is_sleeping_delay_ms} ms sleep probe, observed {probe_delay_ms:.2f} ms"
                    )
                client.post(f"{lane}/_bench/reset_is_sleeping_hits", timeout=2.0).raise_for_status()

            for block in range(blocks):
                # Interleave logos and direct within the block instead of
                # "all logos, then all direct": runner latency drift during a
                # block would otherwise only hit the later series and bias the
                # pooled median difference. The Bresenham distribution spreads
                # SAMPLES_LOGOS logos evenly around SAMPLES_DIRECT direct
                # samples; the pooled statistic is unchanged.
                sent_logos = 0
                for d in range(samples_direct):
                    due = int((d + 1) * samples_logos / samples_direct) - sent_logos
                    for _ in range(due):
                        _do_logos(client)
                        sent_logos += 1
                    _do_direct(client)
                while sent_logos < samples_logos:
                    _do_logos(client)
                    sent_logos += 1
                print(f"  [block {block + 1}/{blocks}] logos={len(logos_ns)} direct={len(direct_ns)}")

            sleep_probe_hits = 0
            try:
                hits_resp = client.get(f"{lane}/_bench/is_sleeping_hits", timeout=2.0)
                if hits_resp.status_code == 200:
                    sleep_probe_hits = int(hits_resp.json().get("hits", 0))
            except Exception:  # noqa: BLE001
                sleep_probe_hits = -1

        # -- 5. report ----------------------------------------------------------
        ov = overhead_ns(logos_ns, direct_ns)
        verdict_str = overall_verdict(ov["overhead_p50_ns"], ov["overhead_p95_ns"])
        # Issue #165 regression: with an injected /is_sleeping delay and a
        # forced status rebuild (TTL=0), acquire must not await the probe —
        # otherwise overhead ≈ delay. Fail when p50 overhead reaches 25% of
        # the injected delay (well above normal forwarding noise).
        sleep_probe_gate: Optional[Dict[str, Any]] = None
        if is_sleeping_delay_ms > 0:
            limit_ns = int(is_sleeping_delay_ms * 0.25 * 1_000_000)
            sleep_probe_ok = ov["overhead_p50_ns"] < limit_ns
            sleep_probe_gate = {
                "delay_ms": is_sleeping_delay_ms,
                "observed_probe_ms": probe_delay_ms,
                "limit_ns": limit_ns,
                "overhead_p50_ns": ov["overhead_p50_ns"],
                "ok": sleep_probe_ok,
                "hits_during_run": sleep_probe_hits,
            }
            if not sleep_probe_ok:
                verdict_str = "FAIL"
        mode = "streaming TTFT" if stream else "non-streaming e2e"
        result = {
            "scenario": (
                f"logosnode, warm lane, no concurrent requests, {mode} "
                f"POST /v1/chat/completions"
                + (
                    f" (is_sleeping_delay={is_sleeping_delay_ms}ms, ttl={lane_status_ttl_s}s)"
                    if is_sleeping_delay_ms
                    else ""
                )
            ),
            "metric": metric,
            "overhead": ov,
            "summary": {"logos": summarize(logos_ns), "direct": summarize(direct_ns)},
            "phases": merge_phase_totals([t.get("phases", {}) for t in traces]),
            "n_traces": len(traces),
            "verdict": verdict_str,
            "goal_ns": GOAL_NS,
            "p95_goal_ns": P95_GOAL_NS,
            "fail_ns": FAIL_NS,
            "sleep_probe_gate": sleep_probe_gate,
            "env": {
                "python": python,
                "worker_runtime": "Go" if native_binary else "Python",
                "worker_python": None if native_binary else worker_python,
                "orchestrator": orch,
                "mock_lane": lane,
                "db_url_host": db_url.split("@")[-1] if "@" in db_url else db_url,
                "perf_trace": perf_enabled,
                "stream": stream,
                "is_sleeping_delay_ms": is_sleeping_delay_ms,
                "lane_status_ttl_s": lane_status_ttl_s,
            },
        }
        paths = write_reports(result, str(out_dir))
        print(
            f"\n  verdict: {verdict_str} — overhead p50 = {ov['overhead_p50_ns'] / 1000.0:,.1f} µs, "
            f"p95 = {ov['overhead_p95_ns'] / 1000.0:,.1f} µs "
            f"(goals: p50 < {GOAL_NS / 1000.0:,.0f} µs, p95 < {P95_GOAL_NS / 1000.0:,.0f} µs)"
        )
        logos_summary = summarize(logos_ns)
        direct_summary = summarize(direct_ns)
        print(
            f"  logos        = p50 {logos_summary['p50_ns'] / 1000.0:,.1f} µs, "
            f"p95 {logos_summary['p95_ns'] / 1000.0:,.1f} µs (n={len(logos_ns)})"
        )
        print(
            f"  direct       = p50 {direct_summary['p50_ns'] / 1000.0:,.1f} µs, "
            f"p95 {direct_summary['p95_ns'] / 1000.0:,.1f} µs (n={len(direct_ns)})"
        )
        print(f"  report: {paths['md']}")
        return 0
    finally:
        for proc in reversed(procs):
            proc.stop()
        if native_image:
            subprocess.run(["docker", "rm", "-f", native_name], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        for proc in procs:
            if not proc.alive():
                print(f"  [{proc.name}] exited rc={proc.proc.returncode} — last log lines:")
                for line in proc.tail(25).splitlines():
                    print(f"    {line}")


if __name__ == "__main__":
    sys.exit(run())
