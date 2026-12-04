# Per-Request Forwarding Overhead Benchmark

Measures the overhead Logos adds to a request that is forwarded from the
orchestrator to a local workernode and back — scenario: **logosnode provider,
warm lane (model already loaded), no other running requests**. Default CI mode
is **streaming** `POST /v1/chat/completions` measuring **time to first content
chunk** (TTFT), with an artificial `/is_sleeping` delay and
`LOGOS_LANE_STATUS_TTL_S=0` so a regression that awaits the sleep probe on
acquire fails the gate (issue #165). Headline metrics: p50 and p95 of via-Logos
latency minus the matching direct-lane percentile; goals are **< 10 ms p50**
and **< 30 ms p95**. Cloud providers
share the identical path up to the relay target, so the measured orchestrator
phases transfer; only the last network hop differs.

## Workload

CI runs the production Go worker executable against the Python orchestrator, PostgreSQL and a deterministic vLLM-compatible HTTP process. The worker starts its own lane and registers over the production WebSocket. The nodesim environment supplies NVIDIA telemetry and CUDA compiler shims. The model process returns a fixed response of roughly 1.5 KB. The client's first-content time includes authentication, scheduler and database work, the relay and stream delivery. The report also includes the phases exposed by the orchestrator's performance trace.

The director times a direct `/is_sleeping` call before the measured blocks to verify the configured 500 ms delay actually reaches the model process. It resets the probe counter, interleaves routed and direct requests and reports how often the worker queried sleep state. A worker may admit a warm request from its current runtime state while probes run independently. The simulated workload covers one warm lane and one client. GPU execution, TLS, cold starts and multi-tenant load require separate measurements.

| File | Role |
|---|---|
| `run_benchmark.py` | Starts and supervises the processes, times both paths and fetches traces |
| `native_worker.py` | Seeds simulated GPU state, writes one static lane and executes the release binary |
| `mock_vllm.py`, `mock_lane.py` | Provide the vLLM command and its deterministic HTTP/SSE responses |
| `worker_under_test.py`, `fake_lane_handle.py` | Run the previous Python bridge with its injected process handle for comparison |
| `seed.sql` | Populates the benchmark's models, providers, users, permissions and token types |
| `stats.py`, `report.py` | Calculate percentiles and write the JSON and Markdown reports |

## Running locally

Use a Linux Docker host with host networking, `uv` and Python 3.13. Run the following commands at the repository root.

```bash
# 1. Database (throwaway container on port 5433 — the dev stack owns 5432)
docker run -d --name logos-bench-db -e POSTGRES_PASSWORD=root \
  -e POSTGRES_DB=logosdb -p 5433:5432 postgres:17

# 2. Schema (Liquibase CLI bundles its own JRE; --search-path is a global option)
docker run --rm --add-host=host.docker.internal:host-gateway \
  -v "$PWD/logos-webservice/src/main/resources:/resources" \
  liquibase/liquibase:4.28.0 --search-path=/resources migrate \
  --changelog-file=liquibase/changelog/master.xml \
  --url="jdbc:postgresql://host.docker.internal:5433/logosdb" \
  --username=postgres --password=root

# 3. Seed
docker exec -i logos-bench-db psql -U postgres -d logosdb \
  < benchmarks/per_request_overhead/seed.sql

# 4. Build the production executable and the GPU simulator.
docker build --target control-build -f logos-workernode/Dockerfile -t logos-overhead-release logos-workernode
container=$(docker create logos-overhead-release)
docker cp "$container:/worker" /tmp/logos-overhead-worker
docker rm "$container"
docker build -f e2e/harness/nodesim/Dockerfile -t logos-overhead-hardware .

# 5. Prepare the orchestrator, its real classifier and the measured streaming workload.
cd logos-orchestrator
uv sync --locked
.venv/bin/python -c 'from sentence_transformers import SentenceTransformer; SentenceTransformer("all-MiniLM-L6-v2")'
export LOGOS_BENCH_WORKER_BIN=/tmp/logos-overhead-worker LOGOS_BENCH_WORKER_IMAGE=logos-overhead-hardware
export HF_HUB_OFFLINE=1 LOGOS_BENCH_STREAM=1 LOGOS_LANE_STATUS_TTL_S=0 LOGOS_BENCH_IS_SLEEPING_DELAY_MS=500
.venv/bin/python ../benchmarks/per_request_overhead/run_benchmark.py
.venv/bin/python ../benchmarks/per_request_overhead/pr_comment.py --check
```

For the historical reference, unset both `LOGOS_BENCH_WORKER_BIN` and `LOGOS_BENCH_WORKER_IMAGE`. Create `logos-orchestrator/.venv-worker` with `uv venv .venv-worker` from the orchestrator directory and install `../logos-workernode/requirements-standalone.lock` into it using `uv pip install --python .venv-worker/bin/python --no-deps --require-hashes -r ../logos-workernode/requirements-standalone.lock`. Both variants use the same HTTP model, request director and thresholds.

Reports land in `benchmarks/per_request_overhead/reports/` (`result.json`
+ `report.md` + per-process logs under `reports/run/`).

Tuning knobs (env): `LOGOS_BENCH_WARMUP` (50), `LOGOS_BENCH_SAMPLES_LOGOS`
(100), `LOGOS_BENCH_SAMPLES_DIRECT` (50), `LOGOS_BENCH_BLOCKS` (4),
`LOGOS_BENCH_NO_PERF_TRACE=1` (disable tracing to measure the tracer's own
cost), `HF_HOME`/`HF_HUB_OFFLINE` for the SentenceTransformer the
orchestrator loads in the background (the CI workflow caches the model).

## CI

`.github/workflows/logos_benchmark-overhead.yml` runs the same harness on
every PR (incl. leaving draft) touching `logos/**`, against a
postgres:17 service + Liquibase migration. The job **fails** when p50 exceeds
25 ms or p95 exceeds 150 ms. Results between the 10 ms / 30 ms goals and those
CI thresholds are warnings in the idempotent comment.

## Worker comparison

Three alternating Linux pairs used the same Python orchestrator, PostgreSQL fixture and delayed HTTP engine. Each arm ran 400 verified streaming calls and 200 interleaved direct calls after 50 warm-ups. Median forwarding overhead for the historical Python worker was 8.06 ms at p50 and 15.20 ms at p95. The production Go worker measured 9.00 ms at p50 and 13.61 ms at p95. The median rose by 0.94 ms, and the p95 fell by 1.59 ms. All six local rounds passed the existing 15/150 ms blocking limits. The third pair ran in isolation after PostgreSQL recovery interrupted its initial attempt. Other Docker workloads shared the host during part of the first two pairs. [Per-round results](worker_comparison.json)

## Notes

- The seed's team has **NULL** rate limits on purpose: the schema defaults are
  5 RPM / 10 000 TPM, which would turn the benchmark into a 429 machine after
  five requests.
- `LOGOS_DB_URL` is read at import time by the orchestrator; the director
  sets it in the subprocess environment before start.
- The benchmark's perf-trace endpoint (`/internal/perf_trace/{request_id}`)
  is only reachable with `LOGOS_INTERNAL_SECRET` set and is a no-op (empty
  store) unless `LOGOS_PERF_TRACE=1` — in production it stays disabled.
