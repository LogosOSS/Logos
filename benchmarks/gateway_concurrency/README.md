# Gateway Concurrency & Failover Benchmark

Measures concurrent streaming capacity, added request latency, budget admission
and recovery after the loss of one Go gateway replica. The load generator uses
the public inference URL through Traefik. A synthetic OpenAI-compatible cloud
provider supplies repeatable response sizes and timings.

## Measurements

- **Concurrent streaming.** The load generator fires a wave of requests. The
  provider holds each stream open after its first chunk while the generator
  reads `/internal/gateway_relay_stats` on every replica. The reported peak is
  the sum of each replica's maximum number of active downstream relays.
  On a partial or timed-out wave, replica peaks can occur at different times.
  The report includes the wave size, completed and truncated streams, failures,
  and the observed relay count.
  `LOGOS_GATEWAY_MAX_IN_FLIGHT` limits in-flight requests per replica, including
  detached provider drains. Zero means unlimited. The default ramp tests 8,
  64, 256, 512 and 1024 streams with this setting. With a positive limit the
  ramp reaches 1.5 times the combined configured capacity. Excess requests
  receive HTTP 503. `LOGOS_BENCH_GW_STEPS` selects explicit test sizes.
  The report records the capacity and executor kind reported by each replica
  and labels capacity estimates based on the environment.
  A streaming request counts as successful only once its terminal
  `data: [DONE]` event arrives. The status line is written before the
  completion is relayed, so a stream cut off midway — what killing a
  replica under load produces — still arrives as `HTTP 200`; the failover
  leg classifies such a truncated stream as a connectivity failure.
- **Also measured (budget-admission leg):** admission latency for a key that
  *has* a budget and a month of history behind it — see
  [Budget admission](#budget-admission) below.
- **Not measured:** a real cloud provider's own throttling (the upstream is
  a fake, see below, on purpose), local/mixed-path routing through the
  orchestrator, rate-limit enforcement. The first three legs also leave the
  budget out (`seed.sql` sets it to NULL so it is not what caps
  concurrency there); the budget-admission leg covers it separately.
- **CI gates.** The workflow checks budget-admission p50 and p99 against the
  configured thresholds. The failover gate requires successful new requests
  after the routing allowance. Interrupted streams remain visible in the totals.

## Components

| File | Role |
|---|---|
| `run_benchmark.py` | Director: starts the fake upstream, checks the gateway is reachable, runs all four legs, writes the report. Attaches to the running Compose stack. |
| `fake_cloud_upstream.py` | FastAPI app imitating an OpenAI-shaped `/v1/chat/completions` (streaming SSE + non-streaming), configurable per-token delay. Holds completions open under `/_bench/*` for the concurrency leg |
| `gateway_client.py` | Shared async request helpers used by all legs; aggregates per-replica relay stats |
| `load_generator.py` | Concurrency-ramp leg |
| `latency_diff.py` | Added-latency leg |
| `failover_under_load.py` | Failover-under-load leg (needs 2+ replicas) |
| `budget_admission.py` | Budget-admission leg (needs `seed_budget.sql`) |
| `seed.sql` | Benchmark data (team with **NULL** rate limits/budget, cloud provider pointed at the fake upstream) — idempotent |
| `seed_budget.sql` | Budget-leg data on top of `seed.sql`: application key **with** a budget limit, prices, and a month of `log_entry` history (default 200,000 rows, half unpriced) — idempotent |
| `stats.py` / `report.py` | Percentile statistics, JSON + Markdown report |
| `pr_comment.py` | Posts/updates one PR comment from the report |

## Running locally

Use Docker Compose, `uv` and Python 3.13. Run the following from the repository
directory containing `docker-compose.dev.yaml`.

```bash
# One webservice migrates the shared schema. Traefik sends inference to two Go replicas.
docker compose -f docker-compose.dev.yaml up -d --build --scale logos-gateway=2 \
  traefik logos-rate-gateway logos-db keycloak logos-webservice logos-gateway

# Wait for both gateway health checks before seeding the database and running the test.
docker compose -f docker-compose.dev.yaml up -d --wait --scale logos-gateway=2 logos-gateway

docker exec -i logos-db psql -U postgres -d logosdb \
  < benchmarks/gateway_concurrency/seed.sql
docker exec -i logos-db psql -U postgres -d logosdb -v bench_budget_rows=200000 \
  < benchmarks/gateway_concurrency/seed_budget.sql

# Point the benchmark at Traefik
export LOGOS_BENCH_GW_URL=http://localhost:18081

# Install the benchmark and run it
uv venv benchmarks/gateway_concurrency/.venv
uv pip install --python benchmarks/gateway_concurrency/.venv/bin/python --no-deps --require-hashes \
  -r benchmarks/gateway_concurrency/requirements.lock
benchmarks/gateway_concurrency/.venv/bin/python benchmarks/gateway_concurrency/run_benchmark.py
```

Only 1 replica available (e.g. a quick local check)? Set
`LOGOS_BENCH_GW_SKIP_FAILOVER=1` — the other legs still run. Did not run
`seed_budget.sql`? Set `LOGOS_BENCH_GW_SKIP_BUDGET=1` (without it the leg
reports itself as skipped when the budget key is rejected).

## Budget admission

**Why.** The first three legs run with a key that has no budget, against
an empty `log_entry`. That hides one cost completely: for an application key
with a budget limit, a budget-cache miss sums the key's month of spend
through `log_entry_cost`, and every request of that key that misses the
cache waits for that sum. A row without a stored price is re-priced on every
read, so the refresh time grows with the key's month of traffic. On
production it reached about 50 s at 230,000 such rows. During that time
requests of the key finish together, late, and the long queries hold the
database connections that authentication needs (HTTP 500 after 30 s).

**What.** `seed_budget.sql` creates an application key (`id 502`,
`lg-bench-gw-budget-0000`) with a budget limit far above anything the run
can spend, token prices for the bench model, and a month of successful
direct-cloud history for the key. Psql variables:

| Variable | Default | Meaning |
|---|---|---|
| `bench_budget_rows` | `200000` | history rows for the key, spread from the start of the current month to now |
| `bench_budget_unfinalized` | `50` | percent of those rows left without a stored price (`cost_finalized = FALSE`) |

The leg (`budget_admission.py`) then:

1. times the budget refresh query once in the database (`docker exec <db> psql`),
   with the number of unpriced rows of the key;
2. sends a sequential idle baseline on the budget key;
3. runs `LOGOS_BENCH_GW_BUDGET_CONCURRENCY` (16) workers that send
   non-streaming requests back to back for `LOGOS_BENCH_GW_BUDGET_DURATION_S`
   (default: 2 × `LOGOS_GATEWAY_BUDGET_CACHE_TTL_SECONDS` + 10 s), so the load
   crosses at least one cache expiry (the gateway reloads an expired
   snapshot in the background, so no request should wait for the refresh);
4. times the refresh query again. The gateway finalizes unpriced history in
   the background, so the second figure shows how far that got;
5. reads back each load request's `log_entry` row and takes the time it spent
   in Logos: arrival at the controller to the end of the response, minus the
   provider window. That is the gateway's own cost without the fake
   upstream's fixed delay (and without the Traefik hop), split out into its
   admission part (authentication, rate limit, budget check, reservation).

The report shows baseline vs. load percentiles, the time in Logos, latency per
send-time window (a slow refresh shows as a window whose requests all finish
late together), the status histogram (503 = I/O capacity exhaustion), and both query
timings.

**Threshold.** Set `LOGOS_BENCH_GW_BUDGET_LOGOS_P50_MAX_MS` and/or
`LOGOS_BENCH_GW_BUDGET_LOGOS_P99_MAX_MS` to flag a median or p99 of the time
in Logos above it in the report. The run still exits 0 unless
`LOGOS_BENCH_GW_BUDGET_FAIL_ON_THRESHOLD=1` is also set.

Standalone (stack and fake upstream already up):

```bash
cd benchmarks/gateway_concurrency
.venv/bin/python budget_admission.py
```

## Environment

The failover leg records requests before the kill, requests interrupted by the
kill, requests during the routing update, and requests sent after recovery.
`LOGOS_BENCH_GW_FAILOVER_RECOVERY_S` fixes the routing allowance before the run
(default 5 seconds). CI sets `LOGOS_BENCH_GW_FAILOVER_REQUIRE_RECOVERY=1`:
traffic must succeed before the kill and after that allowance, and those phases
must contain requests. Authorization, routing and rate-limit errors fail the gate
in every phase. A missing or skipped measurement also fails. Requests are never
retried to make the gate pass. Interrupted streams remain failures in the total;
successful recovery does not mean seamless stream failover.

See the module docstrings in `run_benchmark.py`, `gateway_client.py`,
`load_generator.py`, `latency_diff.py`, `failover_under_load.py`, and
`budget_admission.py` for the full list of tunables (concurrency steps, sample counts, durations, the
fallback `LOGOS_GATEWAY_MAX_IN_FLIGHT` used only when the report cannot read
the live per-replica I/O limits).

### CI measurement order

The budget-admission latency gate runs after the interleaved latency warmup
and before the concurrency ramp and failover experiments. The ramp deliberately
can saturate the gateway or a configured I/O limit; measuring admission
immediately afterwards mixes recovery from overload into the steady-load result. Budget measurement also
uses a fixed 15-second warmup at its measured concurrency, recorded separately
in `budget.warmup`, before opening the database measurement window.
`budget.worker_start_interval_ms` records the spacing between initial requests.
Each phase staggers worker starts over one idle round trip, capped at a tenth of
the phase, to avoid synchronized request bursts against the fixed-delay
provider. Each worker then sends requests back to back at the same configured
concurrency.
`LOGOS_BENCH_GW_BUDGET_WARMUP_S` controls this fixed preparation interval.
Measured windows are not retried or filtered, and the p50/p99 thresholds are
unchanged.


### CI database storage

The CI workflow applies `docker-compose.ci.yaml`, which puts its disposable
PostgreSQL data on a 4 GiB tmpfs. Transaction, WAL, `fsync`, and synchronous
commit settings remain enabled. This removes shared runner block-device latency
from the gateway regression test; it does not measure durable-storage performance
or establish production latency guarantees. The report records
`env.database_storage=tmpfs-ci-ephemeral`. Normal development and production
compose configurations retain their persistent storage.
