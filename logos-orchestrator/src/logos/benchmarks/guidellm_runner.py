"""Run a small GuideLLM benchmark and persist its safe summary."""

from __future__ import annotations

import asyncio
import hashlib
import hmac
import ipaddress
import json
import os
import shutil
import sys
import tempfile
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, Awaitable, Callable
from urllib.parse import urlsplit

import httpx

from logos.benchmarks.coding_quality import workload_checks
from logos.benchmarks.configuration import (
    REPORTED_CACHE_DTYPES,
    BenchmarkSettings,
    ServingOverrides,
    canonical_speculative_config,
)
from logos.benchmarks.nightly import (
    NIGHTLY_CONTEXT,
    NIGHTLY_GPU_BUDGET_REASON,
    NIGHTLY_JOB_KIND,
    P95_RECHECK_JOBS,
    P95_RECHECK_RESULT,
    PROGRESS,
    NightlyCapacityDeferred,
)
from logos.benchmarks.nightly_store import write_progress
from logos.benchmarks.optimization import median_latency, p95_latency

DATASET = "openai/gsm8k"
_SECRET_KEYS = {"api_key", "apikey", "authorization", "password", "secret", "token"}
SERVING_KEYS = {
    "tensor_parallel_size",
    "pipeline_parallel_size",
    "attention_backend",
    "kv_cache_dtype",
    "kv_cache_memory_bytes",
    "max_num_seqs",
    "max_num_batched_tokens",
    "enable_prefix_caching",
    "max_model_len",
    "gpu_memory_utilization",
    "quantization",
    "dtype",
    "enforce_eager",
    "disable_custom_all_reduce",
    "hf_overrides",
}

BENCHMARK_JOB_HEADER = "x-logos-benchmark-job-id"
BENCHMARK_PROVIDER_HEADER = "x-logos-benchmark-provider-id"
BENCHMARK_TOKEN_HEADER = "x-logos-benchmark-token"
BENCHMARK_PHASE_HEADER = "x-logos-benchmark-phase"
BENCHMARK_TIMEOUT_SECONDS = 7200
BENCHMARK_LEASE_HEARTBEAT_SECONDS = 15


def credential_transport_is_secure(url: str) -> bool:
    """Allow credentials over HTTPS, or plain HTTP only on loopback."""
    parsed = urlsplit(url)
    if parsed.scheme == "https" and parsed.hostname:
        return True
    if parsed.scheme != "http" or not parsed.hostname:
        return False
    hostname = parsed.hostname.rstrip(".").lower()
    if hostname == "localhost":
        return True
    try:
        return ipaddress.ip_address(hostname).is_loopback
    except ValueError:
        return False


def benchmark_affinity_token(*, secret: str, job_id: int, provider_id: int, model: str) -> str:
    """Sign the worker affinity carried by one internal benchmark job."""
    message = f"{int(job_id)}:{int(provider_id)}:{model}".encode("utf-8")
    return hmac.new(secret.encode("utf-8"), message, hashlib.sha256).hexdigest()


def benchmark_affinity_headers(*, secret: str, job_id: int, provider_id: int, model: str) -> dict[str, str]:
    """Build the short-lived, signed routing headers used by GuideLLM."""
    return {
        BENCHMARK_JOB_HEADER: str(int(job_id)),
        BENCHMARK_PROVIDER_HEADER: str(int(provider_id)),
        BENCHMARK_TOKEN_HEADER: benchmark_affinity_token(
            secret=secret,
            job_id=job_id,
            provider_id=provider_id,
            model=model,
        ),
        BENCHMARK_PHASE_HEADER: "measurement",
    }


def internal_benchmark_target(job_id: int, *, internal_base_url: str | None = None) -> str:
    """Return the private OpenAI-compatible base URL for one benchmark job."""
    internal = (
        internal_base_url
        if internal_base_url is not None
        else os.getenv("LOGOS_BENCHMARK_INTERNAL_BASE_URL", "http://127.0.0.1:8080")
    ).rstrip("/")
    if not credential_transport_is_secure(internal):
        raise ValueError("Internal benchmark credentials require HTTPS or a loopback HTTP URL")
    return f"{internal}/internal/model_benchmarks/jobs/{int(job_id)}"


async def send_warmup_request(
    *,
    target: str,
    model: str,
    api_key: str | None,
    request_headers: dict[str, str] | None,
) -> None:
    """Send one unmeasured completion through the benchmark's exact route."""
    headers = dict(request_headers or {})
    headers[BENCHMARK_PHASE_HEADER] = "warmup"
    if api_key:
        headers["authorization"] = f"Bearer {api_key}"

    normalized_target = target.rstrip("/")
    warmup_url = (
        f"{normalized_target}/chat/completions"
        if urlsplit(normalized_target).path.rstrip("/").endswith("/v1")
        else f"{normalized_target}/v1/chat/completions"
    )

    async with httpx.AsyncClient(timeout=httpx.Timeout(600.0)) as client:
        response = await client.post(
            warmup_url,
            headers=headers,
            json={
                "model": model,
                "messages": [{"role": "user", "content": "Reply with OK."}],
                "max_tokens": 1,
                "stream": False,
            },
        )
    if response.is_error:
        detail = response.text
        if api_key:
            detail = detail.replace(api_key, "[redacted]")
        detail = detail[:500]
        raise RuntimeError(f"Benchmark warm-up failed with HTTP {response.status_code}: {detail}")


def resolve_benchmark_target(
    target: str,
    *,
    logos_domain: str | None = None,
    internal_base_url: str | None = None,
) -> str:
    """Use the container-local API when benchmarking this Logos instance."""
    normalized = target.rstrip("/")
    configured_domain = (logos_domain if logos_domain is not None else os.getenv("LOGOS_DOMAIN", "")).strip()
    if not is_logos_benchmark_target(normalized, logos_domain=configured_domain):
        return normalized

    internal = (
        internal_base_url
        if internal_base_url is not None
        else os.getenv("LOGOS_BENCHMARK_INTERNAL_BASE_URL", "http://127.0.0.1:8080")
    ).rstrip("/")
    if not credential_transport_is_secure(internal):
        raise ValueError("Internal benchmark credentials require HTTPS or a loopback HTTP URL")
    path = urlsplit(normalized).path.rstrip("/")
    return f"{internal}{path}"


def is_logos_benchmark_target(target: str, *, logos_domain: str | None = None) -> bool:
    """Return whether ``target`` addresses this configured Logos instance."""
    configured_domain = (logos_domain if logos_domain is not None else os.getenv("LOGOS_DOMAIN", "")).strip()
    if not configured_domain:
        return False
    domain_url = configured_domain if "://" in configured_domain else f"//{configured_domain}"
    return urlsplit(target).hostname == urlsplit(domain_url).hostname


def redact_secrets(value: Any) -> Any:
    """Remove credential-like fields recursively before persistence."""
    if isinstance(value, dict):

        def is_secret_key(key: object) -> bool:
            normalized = str(key).lower()
            return normalized in _SECRET_KEYS or normalized.endswith(
                ("-api-key", "_api_key", "-authorization", "_authorization", "-secret", "_secret", "-token", "_token")
            )

        return {key: redact_secrets(item) for key, item in value.items() if not is_secret_key(key)}
    if isinstance(value, list):
        return [redact_secrets(item) for item in value]
    return value


def build_scenario(
    *,
    target: str,
    model: str,
    api_key: str | None,
    samples: int,
    max_output_tokens: int,
    report_path: Path,
    request_headers: dict[str, str] | None = None,
    settings: BenchmarkSettings | None = None,
) -> dict[str, Any]:
    """Build a reproducible scenario from the selected text dataset."""
    settings = settings or BenchmarkSettings()
    backend: dict[str, Any] = {
        "kind": "openai_http",
        "target": target.rstrip("/"),
        "model": model,
        "request_format": "/v1/chat/completions",
        "extras": {"body": {"max_tokens": max_output_tokens}},
    }
    if api_key:
        backend["api_key"] = api_key
    if request_headers:
        # GuideLLM does not apply ``extras.headers`` to its separate
        # ``GET /health`` validation request.  A signed, job-scoped benchmark
        # route therefore cannot authenticate that probe.  The explicit
        # warm-up request above already validates the exact completion route
        # with the affinity headers before GuideLLM starts measuring.
        backend["validate_backend"] = False
        backend["extras"]["headers"] = dict(request_headers)

    return {
        "metadata": {"labels": {"dataset": settings.dataset, "purpose": "logos-model-provider-performance"}},
        "spec": {
            "backend": backend,
            "profile": (
                {"kind": "synchronous"}
                if settings.profile == "synchronous"
                else {"kind": "concurrent", "streams": settings.concurrency}
            ),
            "constraints": [
                {"kind": "max_requests", "count": samples},
                {"kind": "max_errors", "count": 1},
            ],
            "data": [
                {
                    "kind": "huggingface",
                    "source": settings.dataset,
                    "load_kwargs": {"name": settings.subset, "split": settings.split},
                }
            ],
            "data_column_mapper": {
                "kind": "generative_column_mapper",
                "column_mappings": {"text_column": settings.text_column},
            },
            "data_loader": {"kind": "pytorch", "samples": samples, "shuffle": False},
            "seed": {"kind": "static", "value": settings.seed},
            "metrics": {"kind": "generative", "sample_size": 0},
            "outputs": [{"kind": "json", "path": str(report_path)}],
        },
    }


_EXTRA_SERVING_FLAGS = {
    "pipeline_parallel_size": "--pipeline-parallel-size",
    "max_num_batched_tokens": "--max-num-batched-tokens",
    "hf_overrides": "--hf-overrides",
}


def apply_serving_overrides(current: dict[str, Any], overrides: ServingOverrides) -> dict[str, Any]:
    """Merge selected values while preserving unrelated worker configuration."""
    result = dict(current)
    extra_args = list(result.get("extra_args") or [])
    for key, value in overrides.model_dump(exclude_none=True).items():
        flag = _EXTRA_SERVING_FLAGS.get(key)
        if flag is None:
            result[key] = value
            continue
        cleaned = []
        index = 0
        while index < len(extra_args):
            arg = str(extra_args[index])
            if arg == flag:
                index += 2
                continue
            if not arg.startswith(flag + "="):
                cleaned.append(arg)
            index += 1
        extra_args = cleaned + [flag, json.dumps(value) if isinstance(value, dict) else str(value)]
    if extra_args or "extra_args" in result:
        result["extra_args"] = extra_args
    return result


def lane_is_serving(lane: dict[str, Any]) -> bool:
    return lane.get("runtime_state") in {"loaded", "running"} and lane.get("sleep_state") != "sleeping"


def benchmark_model_lane(snapshot: dict[str, Any] | None, model: str, *, lane_id: str | None = None) -> dict[str, Any]:
    runtime = (snapshot or {}).get("runtime")
    lanes = runtime.get("lanes") if isinstance(runtime, dict) else None
    if not isinstance(lanes, list):
        lanes = []
    matching = [lane for lane in lanes if isinstance(lane, dict) and lane.get("model") == model]
    if lane_id is not None:
        lane = next((lane for lane in matching if lane.get("lane_id") == lane_id), None)
        if lane is None:
            raise RuntimeError(f"Nightly benchmark lane '{lane_id}' for '{model}' is missing from worker status")
        return lane
    return next((lane for lane in matching if lane_is_serving(lane)), matching[0] if matching else {})


def extract_serving_configuration(
    snapshot: dict[str, Any] | None, model: str, *, lane_id: str | None = None
) -> dict[str, Any]:
    """Capture the live settings for the requested lane or the eligible replica."""
    return lane_serving_configuration(benchmark_model_lane(snapshot, model, lane_id=lane_id))


def lane_serving_configuration(lane: dict[str, Any]) -> dict[str, Any]:
    """Capture only public settings from one worker lane."""
    lane_config = lane.get("lane_config")
    if not isinstance(lane_config, dict):
        lane_config = {}
    vllm_config = lane_config.get("vllm_config")
    if not isinstance(vllm_config, dict):
        vllm_config = {}
    result = {key: vllm_config[key] for key in SERVING_KEYS if key in vllm_config}
    extra_args = list(vllm_config.get("extra_args") or [])
    for key, flag in _EXTRA_SERVING_FLAGS.items():
        aliases = (flag, "-pp") if key == "pipeline_parallel_size" else (flag,)
        for index, arg in enumerate(extra_args):
            name, has_value, inline_value = str(arg).partition("=")
            if name not in aliases:
                continue
            raw = inline_value if has_value else extra_args[index + 1] if index + 1 < len(extra_args) else None
            if raw is not None:
                try:
                    result[key] = json.loads(raw)
                except (ValueError, TypeError):
                    result[key] = raw
    if isinstance(vllm_config.get("speculative_config"), str):
        result["speculative_config"] = canonical_speculative_config(vllm_config["speculative_config"])
    for field in lane.get("nightly_blocked_vllm_fields") or []:
        result.pop(field, None)
    launch = lane.get("launch_settings")
    if isinstance(launch, dict):
        # The launched process is authoritative, even when an opaque override
        # makes one of its settings unknown. Older workers omit this report.
        result.pop("kv_cache_dtype", None)
        result.pop("speculative_config", None)
        dtype = launch.get("kv_cache_dtype")
        if isinstance(dtype, str) and dtype in REPORTED_CACHE_DTYPES:
            result["kv_cache_dtype"] = dtype
        speculation = launch.get("speculative_config")
        if isinstance(speculation, str):
            result["speculative_config"] = canonical_speculative_config(speculation)
    # The worker includes global flags, aliases and lane override precedence.
    # Older workers without this field cannot establish an implicit default.
    backend_metrics = lane.get("backend_metrics")
    if isinstance(backend_metrics, dict):
        pipeline_size = backend_metrics.get("pipeline_parallel_size")
        if type(pipeline_size) is int and pipeline_size > 0:
            result["pipeline_parallel_size"] = pipeline_size
    if "kv_cache_memory_bytes" in result:
        result["kv_cache_memory"] = result.pop("kv_cache_memory_bytes")
    if lane_config.get("gpu_devices"):
        result["gpu_devices"] = lane_config["gpu_devices"]
    if lane.get("command"):
        result["command"] = lane["command"]
    return redact_secrets(result)


def successful_summary(
    report: dict[str, Any],
    *,
    model_provider_id: int,
    expected_samples: int,
    serving_configuration: dict[str, Any],
    dataset: str = DATASET,
) -> dict[str, Any]:
    """Normalize exactly one complete, error-free benchmark result."""
    for benchmark in report.get("benchmarks", []):
        metrics = benchmark.get("metrics", {})
        totals = metrics.get("request_totals", {})
        successful = int(totals.get("successful", 0))
        incomplete = int(totals.get("incomplete", 0))
        errored = int(totals.get("errored", 0))
        total = int(totals.get("total", 0))
        if successful != expected_samples or total != expected_samples or incomplete or errored:
            continue

        end_time = benchmark.get("end_time")
        if end_time is None:
            end_time = benchmark.get("scheduler_metrics", {}).get("measure_end_time")
        recorded_at = (
            datetime.fromtimestamp(float(end_time), timezone.utc)
            if end_time is not None
            else datetime.now(timezone.utc)
        )
        start_time = benchmark.get("start_time")
        if start_time is None:
            start_time = benchmark.get("scheduler_metrics", {}).get("measure_start_time")
        return {
            "model_provider_id": model_provider_id,
            "configuration": {
                "tool": "guidellm",
                "measurement": {
                    "started_at": (
                        datetime.fromtimestamp(float(start_time), timezone.utc).isoformat()
                        if start_time is not None
                        else None
                    ),
                    "ended_at": recorded_at.isoformat() if end_time is not None else None,
                },
                "metadata": redact_secrets(report.get("metadata", {})),
                "scenario": redact_secrets(report.get("config", {})),
                "benchmark": redact_secrets(benchmark.get("config", {})),
                "serving": serving_configuration,
            },
            "dataset": dataset,
            "sample_size": total,
            "metrics": metrics,
            "recorded_at": recorded_at,
        }
    raise RuntimeError(f"GuideLLM did not complete all {expected_samples} requests successfully")


async def run_benchmark_job(
    *,
    job_id: int,
    model_provider_id: int,
    target: str,
    model: str,
    api_key: str | None,
    samples: int,
    max_output_tokens: int,
    serving_configuration: dict[str, Any],
    serving_configuration_getter: Callable[[], dict[str, Any]] | None = None,
    request_headers: dict[str, str] | None = None,
    worker_preparer: Callable[[], Awaitable[bool]] | None = None,
    worker_session_is_current: Callable[[], bool] | None = None,
    settings: BenchmarkSettings | None = None,
    batch_progress: dict[str, int] | None = None,
    finalize: bool = True,
) -> int | None:
    """Execute GuideLLM outside the event loop and update the shared job row."""
    from logos.dbutils.dbmanager import DBManager
    from logos.dbutils.dbmodules import JobStatus

    progress = batch_progress or {}
    with DBManager() as db:
        db.update_job_status(
            job_id,
            JobStatus.RUNNING.value,
            result_payload={**progress, "stage": "preparing_worker", "started_samples": 0, "total_samples": samples},
        )

    settings = settings or BenchmarkSettings()
    owner_task = asyncio.current_task()

    async def renew_lease() -> None:
        while True:
            await asyncio.sleep(BENCHMARK_LEASE_HEARTBEAT_SECONDS)
            try:
                with DBManager() as db:
                    active = db.touch_model_benchmark_job(job_id)
                if job_id in PROGRESS and PROGRESS[job_id].measuring:
                    write_progress(job_id, PROGRESS[job_id].completed, PROGRESS[job_id].total)
            except Exception:
                active = False
            session_current = worker_session_is_current is None or worker_session_is_current()
            if not active or not session_current:
                if owner_task is not None:
                    owner_task.cancel(
                        "Provider restarted or disconnected" if active else "Benchmark cancelled or lease expired"
                    )
                return

    lease_task = asyncio.create_task(renew_lease())
    try:
        snapshot = None
        if settings.workload_id:
            from logos.benchmarks import workloads

            snapshot = workloads.load(settings.workload_id)
            if snapshot["model_name"] != model or snapshot["request_count"] != samples:
                raise ValueError("Snapshot model and request count must match the benchmark")
        guidellm_bin = shutil.which("guidellm")
        if snapshot is None and guidellm_bin is None:
            raise RuntimeError("GuideLLM executable is not installed in the orchestrator")

        if worker_preparer is not None and not await worker_preparer():
            raise RuntimeError("The worker did not prepare the benchmark model. Check its connection and model logs.")

        with DBManager() as db:
            db.update_job_status(
                job_id,
                JobStatus.RUNNING.value,
                result_payload={**progress, "stage": "warming_up", "started_samples": 0, "total_samples": samples},
            )
        await send_warmup_request(
            target=target,
            model=model,
            api_key=api_key,
            request_headers=request_headers,
        )

        with DBManager() as db:
            db.update_job_status(
                job_id,
                JobStatus.RUNNING.value,
                result_payload={**progress, "stage": "benchmarking", "started_samples": 0, "total_samples": samples},
            )

        if job_id in PROGRESS:
            PROGRESS[job_id].start_measurement()

        with tempfile.TemporaryDirectory(prefix="logos-guidellm-") as directory:
            workdir = Path(directory)
            report_path = workdir / "benchmarks.json"
            scenario_path = workdir / "scenario.json"
            if snapshot is not None:
                scenario = {
                    "snapshot": {
                        key: snapshot[key] for key in ("id", "name", "provenance", "request_count", "requests")
                    },
                    "target": target,
                    "model": model,
                    "api_key": api_key,
                    "request_headers": request_headers,
                    "concurrency": settings.concurrency if settings.profile == "concurrent" else 1,
                    "seed": settings.seed,
                    "report_path": str(report_path),
                }
                command = [sys.executable, str(Path(__file__).with_name("guidellm_requests.py")), str(scenario_path)]
            else:
                scenario = build_scenario(
                    target=target,
                    model=model,
                    api_key=api_key,
                    samples=samples,
                    max_output_tokens=max_output_tokens,
                    report_path=report_path,
                    request_headers=request_headers,
                    settings=settings,
                )
                command = [guidellm_bin, "run", "--config", str(scenario_path)]
            scenario_path.write_text(json.dumps(scenario), encoding="utf-8")
            scenario_path.chmod(0o600)
            process = await asyncio.create_subprocess_exec(
                *command,
                stdout=asyncio.subprocess.PIPE,
                stderr=asyncio.subprocess.PIPE,
                env=os.environ.copy(),
                start_new_session=True,
            )
            try:
                stdout, stderr = await asyncio.wait_for(process.communicate(), timeout=BENCHMARK_TIMEOUT_SECONDS)
            except (TimeoutError, asyncio.CancelledError):
                # GuideLLM uses worker processes. Stop the entire group before
                # the caller restores a worker or releases its reservation.
                import signal

                try:
                    os.killpg(process.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                await process.communicate()
                if asyncio.current_task().cancelling():
                    raise
                raise RuntimeError("GuideLLM benchmark timed out after two hours") from None
            if process.returncode != 0:
                output = (stderr or stdout).decode("utf-8", errors="replace")
                if api_key:
                    output = output.replace(api_key, "[redacted]")
                last_line = next((line.strip() for line in reversed(output.splitlines()) if line.strip()), "")
                if snapshot is not None and not last_line.startswith(("Frozen response", "GuideLLM did not complete")):
                    last_line = "Frozen-request measurement failed"
                raise RuntimeError(f"GuideLLM exited with code {process.returncode}: {last_line[:500]}")
            if not report_path.is_file():
                raise RuntimeError("GuideLLM did not create a benchmark report")
            report = json.loads(report_path.read_text(encoding="utf-8"))
            if serving_configuration_getter is not None:
                # Worker preparation can restart the model with different or
                # opaque overrides. Only the measured lane describes this run.
                serving_configuration = serving_configuration_getter()
            summary = successful_summary(
                report,
                model_provider_id=model_provider_id,
                expected_samples=samples,
                serving_configuration=serving_configuration,
                dataset="requests/" + snapshot["id"] if snapshot is not None else settings.dataset,
            )
            if snapshot is not None:
                summary["configuration"]["workload"] = {
                    key: snapshot[key] for key in ("id", "name", "provenance", "request_count")
                }
                if checks := workload_checks(snapshot):
                    summary["configuration"]["workload"]["coding_checks"] = checks
                if snapshot.get("created_at"):
                    created = snapshot["created_at"]
                    summary["configuration"]["workload"]["created_at"] = (
                        created.isoformat() if hasattr(created, "isoformat") else created
                    )

        summary["configuration"]["requested_overrides"] = redact_secrets(
            settings.serving_overrides.model_dump(exclude_none=True)
        )
        with DBManager() as db:
            if (kind := NIGHTLY_JOB_KIND.get()) in P95_RECHECK_JOBS:
                diagnostic = P95_RECHECK_RESULT.get()
                if diagnostic is None or snapshot is None:
                    raise RuntimeError("The p95 diagnostic requires its frozen workload and scheduler context")
                db.update_job_status(
                    job_id,
                    JobStatus.SUCCESS.value,
                    result_payload={
                        "stage": "completed",
                        "diagnostic": kind,
                        "workload_id": snapshot["id"],
                        "median_latency_ms": median_latency(summary),
                        "p95_latency_ms": p95_latency(summary),
                    },
                )
                diagnostic.update(summary)
                return None
            benchmark_id = db.insert_model_provider_benchmark(**summary)
            db.update_job_status(
                job_id,
                JobStatus.SUCCESS.value if finalize else JobStatus.RUNNING.value,
                result_payload={
                    **progress,
                    **({"completed_runs": progress["run_index"]} if progress else {}),
                    "stage": "completed" if finalize else "between_runs",
                    "benchmark_id": benchmark_id,
                },
                error_message=None,
            )
        return benchmark_id
    except asyncio.CancelledError as exc:
        with DBManager() as db:
            db.update_job_status(
                job_id,
                JobStatus.FAILED.value,
                **({"result_payload": {**progress, "stage": "cancelled"}} if progress else {}),
                error_message=str(exc) or "Benchmark cancelled before completion",
            )
        raise
    except Exception as exc:
        message = str(exc)
        if api_key:
            message = message.replace(api_key, "[redacted]")
        with DBManager() as db:
            db.update_job_status(
                job_id,
                JobStatus.FAILED.value,
                error_message=message[:1000],
                result_payload={
                    **progress,
                    "stage": "failed",
                    "failure": {
                        "model": model,
                        "attention_backend": settings.serving_overrides.attention_backend
                        or serving_configuration.get("attention_backend")
                        or "Worker automatic selection",
                        "settings": {
                            **settings.model_dump(mode="json", exclude_none=True),
                            "samples": samples,
                            "max_output_tokens": max_output_tokens,
                        },
                        "details": message[:16000],
                    },
                },
            )
        if NIGHTLY_CONTEXT.get() and getattr(exc, "reason_code", None) == NIGHTLY_GPU_BUDGET_REASON:
            raise NightlyCapacityDeferred(message) from exc
    finally:
        lease_task.cancel()
        await asyncio.gather(lease_task, return_exceptions=True)
