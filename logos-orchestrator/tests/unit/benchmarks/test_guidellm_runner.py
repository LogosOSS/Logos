import asyncio
import importlib
import json
from contextlib import nullcontext
from contextvars import ContextVar
from datetime import datetime, timezone
from pathlib import Path
from unittest.mock import AsyncMock

import pytest

from logos.benchmarks.guidellm_runner import (
    BENCHMARK_PHASE_HEADER,
    BENCHMARK_PROVIDER_HEADER,
    BENCHMARK_TOKEN_HEADER,
    benchmark_affinity_headers,
    build_scenario,
    credential_transport_is_secure,
    extract_serving_configuration,
    internal_benchmark_target,
    is_logos_benchmark_target,
    redact_secrets,
    resolve_benchmark_target,
    run_benchmark_job,
    send_warmup_request,
    successful_summary,
)
from logos.benchmarks.nightly import (
    CAPACITY_WAITING,
    NIGHTLY_CONTEXT,
    NIGHTLY_GPU_BUDGET_REASON,
    NightlyCapacityDeferred,
)
from logos.logosnode_registry import LogosNodeCommandError


@pytest.mark.parametrize("role", [None, "p95_recheck_baseline", "p95_recheck_candidate"])
async def test_saved_requests_use_guidellm_and_persist_only_the_safe_summary(monkeypatch, role):
    runner = importlib.import_module("logos.benchmarks.guidellm_runner")
    dbmanager = importlib.import_module("logos.dbutils.dbmanager")
    workloads = importlib.import_module("logos.benchmarks.workloads")
    from logos.benchmarks.configuration import BenchmarkSettings

    inserted, updates, capture = [], [], {}
    monkeypatch.setattr(runner, "NIGHTLY_JOB_KIND", ContextVar("test_job_kind", default=role))
    monkeypatch.setattr(runner, "P95_RECHECK_RESULT", ContextVar("test_shadow", default=capture))
    snapshot = {
        "id": "a" * 64,
        "name": "Saved requests",
        "provenance": "synthetic",
        "model_name": "org/model",
        "created_at": datetime(2026, 10, 30, tzinfo=timezone.utc),
        "request_count": 1,
        "requests": [
            {
                "source_log_id": 9,
                "body": {
                    "messages": [{"role": "user", "content": "Private input"}],
                    "temperature": 0.2,
                },
            }
        ],
    }

    class DB:
        def __enter__(self):
            return self

        def __exit__(self, *args):
            return False

        def update_job_status(self, *args, **kwargs):
            updates.append((args, kwargs))

        def insert_model_provider_benchmark(self, **summary):
            inserted.append(summary)
            return 42

    async def subprocess(*command, **kwargs):
        assert Path(command[1]).name == "guidellm_requests.py"
        assert kwargs["start_new_session"] is True
        config_path = Path(command[2])
        assert config_path.stat().st_mode & 0o777 == 0o600
        config = json.loads(config_path.read_text())
        assert config["snapshot"]["requests"] == snapshot["requests"] and config["concurrency"] == 4
        assert set(config["snapshot"]) == {"id", "name", "provenance", "request_count", "requests"}
        assert "max_output_tokens" not in config
        Path(config["report_path"]).write_text(
            json.dumps(
                {
                    "metadata": {"guidellm_version": "0.8.1"},
                    "benchmarks": [
                        {
                            "start_time": 1,
                            "end_time": 2,
                            "metrics": {"request_totals": {"total": 1, "successful": 1, "errored": 0, "incomplete": 0}},
                            "config": {"profile": {"kind": "concurrent"}, "strategy": {"max_concurrency": 4}},
                        }
                    ],
                }
            )
        )

        class Process:
            returncode = 0

            async def communicate(self):
                return b"", b""

        return Process()

    monkeypatch.setattr(dbmanager, "DBManager", DB)
    monkeypatch.setattr(workloads, "load", lambda _: snapshot)
    monkeypatch.setattr(runner, "send_warmup_request", AsyncMock())
    monkeypatch.setattr(runner.asyncio, "create_subprocess_exec", subprocess)
    result = await runner.run_benchmark_job(
        job_id=1,
        model_provider_id=2,
        target="http://127.0.0.1:8080",
        model="org/model",
        api_key="private-key",
        samples=1,
        max_output_tokens=512,
        serving_configuration={"kv_cache_dtype": "fp8"},
        serving_configuration_getter=lambda: {"max_num_seqs": 10},
        settings=BenchmarkSettings(workload_id=snapshot["id"], profile="concurrent", concurrency=4),
    )
    if role:
        assert result is None and not inserted
        assert capture["configuration"]["serving"] == {"max_num_seqs": 10}
        assert updates[-1][1]["result_payload"] == {
            "stage": "completed",
            "diagnostic": role,
            "workload_id": snapshot["id"],
            "median_latency_ms": None,
            "p95_latency_ms": None,
        }
        return
    assert result == 42
    assert inserted[0]["configuration"]["tool"] == "guidellm"
    assert inserted[0]["configuration"]["serving"] == {"max_num_seqs": 10}
    assert inserted[0]["configuration"]["workload"]["id"] == snapshot["id"]
    assert inserted[0]["dataset"] == "requests/" + snapshot["id"]
    assert "Private input" not in json.dumps(inserted, default=str)
    assert "private-key" not in json.dumps(inserted, default=str)


@pytest.mark.asyncio
async def test_cancelled_benchmark_is_marked_failed(monkeypatch) -> None:
    updates = []

    class DummyDB:
        def __enter__(self):
            return self

        def __exit__(self, *args):
            return False

        def update_job_status(self, job_id, status, **kwargs):
            updates.append((job_id, status, kwargs))

    async def cancelled_preparation():
        raise asyncio.CancelledError

    runner = importlib.import_module("logos.benchmarks.guidellm_runner")
    dbmanager = importlib.import_module("logos.dbutils.dbmanager")
    monkeypatch.setattr(runner.shutil, "which", lambda _: "/usr/bin/guidellm")
    monkeypatch.setattr(dbmanager, "DBManager", DummyDB)

    with pytest.raises(asyncio.CancelledError):
        await run_benchmark_job(
            job_id=7,
            model_provider_id=31,
            target="http://127.0.0.1:8080/v1",
            model="org/model",
            api_key=None,
            samples=5,
            max_output_tokens=32,
            serving_configuration={},
            worker_preparer=cancelled_preparation,
        )

    assert updates[-1] == (
        7,
        "failed",
        {"error_message": "Benchmark cancelled before completion"},
    )


@pytest.mark.asyncio
async def test_expired_lease_cancels_benchmark(monkeypatch) -> None:
    updates = []

    class DummyDB:
        def __enter__(self):
            return self

        def __exit__(self, *args):
            return False

        def update_job_status(self, job_id, status, **kwargs):
            updates.append((job_id, status, kwargs))

        def touch_model_benchmark_job(self, job_id):
            return False

    async def slow_preparation():
        await asyncio.sleep(10)
        return True

    runner = importlib.import_module("logos.benchmarks.guidellm_runner")
    dbmanager = importlib.import_module("logos.dbutils.dbmanager")
    monkeypatch.setattr(runner, "BENCHMARK_LEASE_HEARTBEAT_SECONDS", 0)
    monkeypatch.setattr(runner.shutil, "which", lambda _: "/usr/bin/guidellm")
    monkeypatch.setattr(dbmanager, "DBManager", DummyDB)

    with pytest.raises(asyncio.CancelledError):
        await run_benchmark_job(
            job_id=7,
            model_provider_id=31,
            target="http://127.0.0.1:8080/v1",
            model="org/model",
            api_key=None,
            samples=5,
            max_output_tokens=32,
            serving_configuration={},
            worker_preparer=slow_preparation,
        )

    assert updates[-1][2]["error_message"] == "Benchmark cancelled or lease expired"


def test_build_scenario_uses_fixed_gsm8k_test_split() -> None:
    affinity_headers = benchmark_affinity_headers(
        secret="internal-secret",
        job_id=17,
        provider_id=23,
        model="Qwen/Qwen2.5-Coder-7B-Instruct-AWQ",
    )
    scenario = build_scenario(
        target="https://provider.example/",
        model="Qwen/Qwen2.5-Coder-7B-Instruct-AWQ",
        api_key="provider-secret",
        samples=5,
        max_output_tokens=512,
        report_path=Path("/tmp/benchmarks.json"),
        request_headers=affinity_headers,
    )

    assert scenario["spec"]["backend"]["target"] == "https://provider.example"
    assert scenario["spec"]["backend"]["api_key"] == "provider-secret"
    assert scenario["spec"]["data"][0]["source"] == "openai/gsm8k"
    assert scenario["spec"]["data"][0]["load_kwargs"] == {"name": "main", "split": "test"}
    assert scenario["spec"]["data_loader"]["samples"] == 5
    assert scenario["spec"]["backend"]["validate_backend"] is False
    assert scenario["spec"]["backend"]["extras"]["headers"][BENCHMARK_PROVIDER_HEADER] == "23"
    assert scenario["spec"]["backend"]["extras"]["headers"][BENCHMARK_PHASE_HEADER] == "measurement"
    assert scenario["spec"]["backend"]["extras"]["headers"][BENCHMARK_TOKEN_HEADER]


@pytest.mark.asyncio
async def test_warmup_request_uses_affinity_without_becoming_a_measurement(monkeypatch) -> None:
    response = AsyncMock()
    response.is_error = False
    post = AsyncMock(return_value=response)

    class Client:
        def __init__(self, **kwargs):
            pass

        async def __aenter__(self):
            return self

        async def __aexit__(self, *args):
            return False

        async def post(self, *args, **kwargs):
            return await post(*args, **kwargs)

    runner = importlib.import_module("logos.benchmarks.guidellm_runner")
    monkeypatch.setattr(runner.httpx, "AsyncClient", Client)
    headers = benchmark_affinity_headers(secret="secret", job_id=1, provider_id=2, model="org/model")

    await send_warmup_request(
        target="http://logos.internal",
        model="org/model",
        api_key="api-secret",
        request_headers=headers,
    )

    call = post.await_args
    assert call.args[0] == "http://logos.internal/v1/chat/completions"
    assert call.kwargs["headers"][BENCHMARK_PHASE_HEADER] == "warmup"
    assert call.kwargs["headers"]["authorization"] == "Bearer api-secret"
    assert call.kwargs["json"]["max_tokens"] == 1


@pytest.mark.asyncio
async def test_warmup_redacts_secrets_before_truncating_error_details(monkeypatch) -> None:
    class Response:
        is_error = True
        status_code = 401
        text = "x" * 499 + "api-secret"

    class Client:
        def __init__(self, **kwargs):
            pass

        async def __aenter__(self):
            return self

        async def __aexit__(self, *args):
            return False

        async def post(self, *args, **kwargs):
            return Response()

    runner = importlib.import_module("logos.benchmarks.guidellm_runner")
    monkeypatch.setattr(runner.httpx, "AsyncClient", Client)

    with pytest.raises(RuntimeError) as exc_info:
        await send_warmup_request(
            target="http://127.0.0.1:8080",
            model="org/model",
            api_key="api-secret",
            request_headers={},
        )

    assert "api-secret" not in str(exc_info.value)


def test_resolve_benchmark_target_uses_internal_api_for_own_domain() -> None:
    assert (
        resolve_benchmark_target(
            "https://logos-dev.aet.cit.tum.de/v1/",
            logos_domain="logos-dev.aet.cit.tum.de",
            internal_base_url="http://127.0.0.1:8080",
        )
        == "http://127.0.0.1:8080/v1"
    )


def test_internal_benchmark_target_is_job_scoped() -> None:
    assert (
        internal_benchmark_target(17, internal_base_url="http://127.0.0.1:8080/")
        == "http://127.0.0.1:8080/internal/model_benchmarks/jobs/17"
    )


def test_internal_benchmark_target_rejects_plaintext_non_loopback_transport() -> None:
    with pytest.raises(ValueError, match="HTTPS or a loopback"):
        internal_benchmark_target(17, internal_base_url="http://orchestrator.internal:8080")


def test_credential_transport_accepts_https_and_loopback_only() -> None:
    assert credential_transport_is_secure("https://provider.example/v1")
    assert credential_transport_is_secure("http://localhost:8080/v1")
    assert credential_transport_is_secure("http://127.0.0.1:8080/v1")
    assert not credential_transport_is_secure("http://provider.example/v1")


def test_resolve_benchmark_target_preserves_external_provider() -> None:
    assert (
        resolve_benchmark_target(
            "https://provider.example/v1/",
            logos_domain="logos-dev.aet.cit.tum.de",
            internal_base_url="http://127.0.0.1:8080",
        )
        == "https://provider.example/v1"
    )


def test_only_configured_logos_domain_is_an_internal_benchmark_target() -> None:
    assert is_logos_benchmark_target(
        "https://logos-dev.aet.cit.tum.de/v1",
        logos_domain="logos-dev.aet.cit.tum.de",
    )
    assert not is_logos_benchmark_target(
        "https://provider.example/v1",
        logos_domain="logos-dev.aet.cit.tum.de",
    )


def test_redaction_and_serving_snapshot_never_keep_credentials() -> None:
    snapshot = {
        "runtime": {
            "lanes": [
                {
                    "model": "Qwen/Qwen2.5",
                    "lane_config": {
                        "gpu_devices": "1",
                        "vllm_config": {
                            "tensor_parallel_size": 1,
                            "max_model_len": 40960,
                            "kv_cache_memory_bytes": "4G",
                            "api_key": "must-not-survive",
                        },
                    },
                }
            ]
        }
    }

    serving = extract_serving_configuration(snapshot, "Qwen/Qwen2.5")

    assert serving == {
        "tensor_parallel_size": 1,
        "max_model_len": 40960,
        "kv_cache_memory": "4G",
        "gpu_devices": "1",
    }
    assert redact_secrets({"nested": {"token": "secret", "safe": 1}}) == {"nested": {"safe": 1}}
    assert redact_secrets({"headers": {BENCHMARK_TOKEN_HEADER: "signed", "accept": "json"}}) == {
        "headers": {"accept": "json"}
    }


def test_successful_summary_requires_every_requested_sample() -> None:
    report = {
        "config": {"backend": {"api_key": "secret", "model": "Qwen/Qwen2.5"}},
        "benchmarks": [
            {
                "config": {"profile": {"kind": "synchronous"}},
                "metrics": {"request_totals": {"successful": 5, "incomplete": 0, "errored": 0, "total": 5}},
            }
        ],
    }

    summary = successful_summary(
        report,
        model_provider_id=3,
        expected_samples=5,
        serving_configuration={"tensor_parallel_size": 1},
    )

    assert summary["sample_size"] == 5
    assert summary["configuration"]["serving"] == {"tensor_parallel_size": 1}
    assert "api_key" not in summary["configuration"]["scenario"]["backend"]

    with pytest.raises(RuntimeError, match="all 6 requests"):
        successful_summary(
            report,
            model_provider_id=3,
            expected_samples=6,
            serving_configuration={},
        )


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("nightly", "reason", "defers"),
    [
        (False, None, False),
        (True, None, False),
        (False, NIGHTLY_GPU_BUDGET_REASON, False),
        (True, NIGHTLY_GPU_BUDGET_REASON, True),
    ],
)
async def test_worker_preparation_failure_keeps_specific_error_and_skips_warmup(monkeypatch, nightly, reason, defers):
    updates = []

    class DummyDB:
        def __enter__(self):
            return self

        def __exit__(self, *args):
            return False

        def update_job_status(self, job_id, status, **kwargs):
            updates.append((job_id, status, kwargs))

    error = (
        "GPU 0 lacks free memory for warm-up"
        if reason
        else "Benchmark model 'org/model' on worker 7: Not enough host RAM to load the model."
    )
    runner = importlib.import_module("logos.benchmarks.guidellm_runner")
    monkeypatch.setattr(runner.shutil, "which", lambda _: "/usr/bin/guidellm")
    monkeypatch.setattr(importlib.import_module("logos.dbutils.dbmanager"), "DBManager", DummyDB)
    warmup = AsyncMock()
    monkeypatch.setattr(runner, "send_warmup_request", warmup)
    failure = LogosNodeCommandError(error, reason_code=reason) if reason else RuntimeError(error)
    token = NIGHTLY_CONTEXT.set(nightly)
    try:
        outcome = pytest.raises(NightlyCapacityDeferred, match=CAPACITY_WAITING) if defers else nullcontext()
        with outcome as deferred:
            await run_benchmark_job(
                job_id=7,
                model_provider_id=31,
                target="http://127.0.0.1:8080/v1",
                model="org/model",
                api_key=None,
                samples=5,
                max_output_tokens=32,
                serving_configuration={},
                worker_preparer=AsyncMock(side_effect=failure),
            )
    finally:
        NIGHTLY_CONTEXT.reset(token)
    if deferred is not None:
        assert deferred.value.detail == error
        assert deferred.value.__cause__ is failure
    assert updates[-1][0:2] == (7, "failed")
    assert updates[-1][2]["error_message"] == error
    failure = updates[-1][2]["result_payload"]["failure"]
    assert failure["details"] == error
    assert failure["model"] == "org/model"
    assert failure["settings"]["max_output_tokens"] == 32
    warmup.assert_not_awaited()


@pytest.mark.parametrize(
    "extra_args,expected",
    [
        ([], None),
        (["--pipeline-parallel-size", "2"], 2),
        (["--pipeline-parallel-size=3"], 3),
        (["-pp", "2"], 2),
        (["-pp=3"], 3),
        (["--pipeline-parallel-size", "2", "-pp=3"], 3),
    ],
)
def test_legacy_lane_only_records_explicit_pipeline_parallelism(extra_args, expected):
    snapshot = {
        "runtime": {
            "lanes": [
                {
                    "model": "m",
                    "lane_config": {"vllm": True, "vllm_config": {"tensor_parallel_size": 1, "extra_args": extra_args}},
                }
            ]
        }
    }
    assert extract_serving_configuration(snapshot, "m").get("pipeline_parallel_size") == expected


@pytest.mark.parametrize("effective_size", [1, 2, 4])
def test_benchmark_uses_worker_reported_effective_pipeline_parallelism(effective_size):
    snapshot = {
        "runtime": {
            "lanes": [
                {
                    "model": "m",
                    "lane_config": {
                        "vllm": True,
                        "vllm_config": {"extra_args": ["--pipeline-parallel-size", "3"]},
                    },
                    "backend_metrics": {"pipeline_parallel_size": effective_size},
                }
            ]
        }
    }
    assert extract_serving_configuration(snapshot, "m")["pipeline_parallel_size"] == effective_size


def test_missing_worker_configuration_does_not_invent_pipeline_parallelism():
    snapshot = {"runtime": {"lanes": [{"model": "m", "lane_config": {"vllm": True}}]}}
    assert "pipeline_parallel_size" not in extract_serving_configuration(snapshot, "m")


@pytest.mark.parametrize(
    "times",
    [{"start_time": 100, "end_time": 160}, {"scheduler_metrics": {"measure_start_time": 100, "measure_end_time": 160}}],
)
def test_summary_preserves_report_measurement_times(times):
    report = {
        "benchmarks": [
            {**times, "metrics": {"request_totals": {"successful": 1, "total": 1, "incomplete": 0, "errored": 0}}}
        ]
    }
    result = successful_summary(report, model_provider_id=1, expected_samples=1, serving_configuration={})
    assert result["configuration"]["measurement"] == {
        "started_at": "1970-01-01T00:01:40+00:00",
        "ended_at": "1970-01-01T00:02:40+00:00",
    }


def test_summary_does_not_invent_missing_measurement_times():
    report = {
        "benchmarks": [{"metrics": {"request_totals": {"successful": 1, "total": 1, "incomplete": 0, "errored": 0}}}]
    }
    result = successful_summary(report, model_provider_id=1, expected_samples=1, serving_configuration={})
    assert result["configuration"]["measurement"] == {"started_at": None, "ended_at": None}
