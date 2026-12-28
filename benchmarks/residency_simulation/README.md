# GPU-less residency simulation (CI reporter)

Functional exercise of residency policies (`demand` / `lru` / `simple`) against the real
orchestrator and workernode with a fake vLLM below the worker. **Not a GPU
performance benchmark** — timings are synthetic; results must not make
scientific claims.

The E2E suite brings up the dual-Ada benchmark topology, runs the integrated
tests, and writes observations to `E2E_SIM_REPORT_PATH`. This directory
**gates and comments** on those facts.

After the functional gate, CI exercises all three policies with the same four schedules of 25 streaming requests.
The workflow run ID determines the seed. Rerunning that ID replays the schedules; a new run generates new ones. Each active model lane runs an [AISim vLLM scheduler](../aisim/README.md) using the existing dual-Ada
timing calibration. The orchestrator and workers make the routing and residency decisions. The policy comparison
includes those decisions, cold starts, wakes and the HTTP stream through the orchestrator.

For the 1,500-request profiles and the historical comparison, see
[Paper replay](PAPER_REPLAY.md). The optional `--paper-workload` adapter uses
the same input generator in the AISim runner. The CI smoke workload stays small.
The [Go scheduler replay](SCHEDULER_REPLAY.md) compares both estimator
versions on identical decisions and runs both scheduling policies freely.
The [worker feedback experiment](WORKER_FEEDBACK.md) separates fast
occupancy signals from periodic engine telemetry and measures the transport.
The [placement comparison](PLACEMENT_REPLAY.md) checks queue delays, model
activations and performance by workload and model, with separate hardware runs.
The [model-switch replay](SWITCH_REPLAY.md) compares full unload and reload
with sleep and wake, including a low-frequency model that needs two devices.

## Layout

| Path | Role |
|---|---|
| `SCHEMA.md` | JSON field contract for emitters and the gate |
| `report.py` | Schema validation, fail-closed gate, markdown tables |
| `pr_comment.py` | Aggregate matrix legs; markdown / optional API post |
| `tests/` | Parse, startup failure, partial data, invalid schema, mocked API, workflow contract |

Idempotent PR comment anchor: `<!-- logos-residency-simulation-bench -->`.

## Local checks (no Docker)

```bash
python -m pytest benchmarks/residency_simulation/tests -q
E2E_SIM_SOURCE_SHA=$(git rev-parse HEAD) \
LOGOS_SIM_REPORT_DIR=/tmp/sim-reports \
LOGOS_BENCH_PR_COMMENT_DRY_RUN=1 \
  python benchmarks/residency_simulation/pr_comment.py
```

## CI

Workflow: `.github/workflows/logos_benchmark-simulation.yml`

- Checks out `pull_request.head.sha` (not the merge ref); sets `E2E_SIM_SOURCE_SHA` to that head.
- Matrix `E2E_RESIDENCY_POLICY=demand|lru|simple` with isolated compose projects and ports.
- `simulate` (read-only): compose `--benchmark-topology`, bootstrap, pytest + JUnit, upload per-policy artifacts; always tear down its project.
- `aggregate` (read-only): download artifacts (tolerant), render `comment.md`, upload it, then fail the gate if red.
- `post-comment` (write token): downloads `comment.md` only and posts via inline `actions/github-script@v9` — no PR checkout or PR Python. Forks soft-fail the post step; the gate stays red.
- Missing integrated `junit.xml` fails even when `junit-gpu.xml` is present.
- Missing artifacts still render and post a red comment (`NOTAVAILABLE` cells).
