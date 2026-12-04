# Agent Core worker API comparison

The comparison drives an enrolled worker against the Python Agent Core and its native Go candidate. Both use a real PostgreSQL server. The two model sockets serve deterministic responses and verify the peer tag, worker proof, cloud grant, request body, and duplicate query arguments. The client verifies the response bytes and headers. Grant reads use the session's actual owner and repository link.

Each API container has one CPU and 768 MiB RAM. Docker provides a shared network namespace containing only loopback, disposable Unix sockets, synthetic credentials, and a temporary PostgreSQL 17 database. The Python server runs with its background repository pollers disabled. Three rounds alternate the order of the implementations. Eight clients send 16 warm-up requests, followed by 512 measured requests per route in each round. The report stores per-round percentiles and throughput. A median p95 or p99 increase above both 10% and 1 ms, or a throughput loss above 10%, fails the comparison.

| Route | Python p95 | Go p95 | Python requests/s | Go requests/s |
|---|---:|---:|---:|---:|
| Session egress grant | 14.184 ms | 3.003 ms | 798 | 6,361 |
| Local model socket | 56.222 ms | 2.031 ms | 194 | 7,345 |
| Cloud model socket | 52.387 ms | 2.164 ms | 197 | 6,050 |

These are local transport and authorization measurements on ARM64. The fixture returns two SSE records without generating model tokens. The Go model client reuses connections to its gateway socket. The native candidate is exercised separately while other Agent Core routes continue to run on Python. [All rounds](result.json)

To reproduce from the repository root, build the original runner from `cfd5f149ea230b58c5611e14ed18e03e98bdb9b6` and the candidate on the same architecture.

```sh
scratch=$(mktemp -d)
git worktree add --detach "$scratch/reference" cfd5f149ea230b58c5611e14ed18e03e98bdb9b6
docker build -t logos-relay-python:reference -f "$scratch/reference/logos-agent/Dockerfile" "$scratch/reference"
docker build -t logos-agent-api:comparison logos-agent/go
python3 benchmarks/agent_worker_api/compare.py --baseline logos-relay-python:reference \
  --candidate logos-agent-api:comparison --output "$scratch/core-comparison.json"
```

## Worker registration and operator sessions

The heartbeat replay authenticates the worker, checks the installation binding, updates its durable registration and verifies the returned command list. The event replay presents an RS256 operator token using a local JWKS HTTP endpoint, checks the active PostgreSQL role and verifies five consecutive events from a paginated session log. Both arms use image limits, client concurrency and regression thresholds from the table above. The event comparison includes the session lookup and workspace relation in the Python implementation and the smaller session lookup in Go. Signing keys remain cached between requests in both arms. [All rounds](operator-results.json)

| Route | Python p95 | Go p95 | Python p99 | Go p99 | Python requests/s | Go requests/s |
|---|---:|---:|---:|---:|---:|---:|
| Worker heartbeat | 11.349 ms | 4.280 ms | 16.549 ms | 6.211 ms | 1,234 | 5,396 |
| Operator session events | 12.141 ms | 3.377 ms | 14.279 ms | 12.333 ms | 831 | 5,939 |

Pass `--scenarios heartbeat events` to the comparison command to repeat these two routes.

## Durable writes and session lists

Each write trial sends an authenticated update to a session's delivery-attempt count, receives its result and immediately resends the same operation and request ID. The client checks both results. It also checks the PostgreSQL counter outside the timed interval: each logical operation, including warm-up, must increment exactly once. The duration and rate below describe that pair of HTTP requests. The session-list case authenticates an RS256 operator and verifies the returned workspace, accumulated pause time and current memory.

The initial three-round run used the same one-CPU quota and 512 samples per route as the other comparisons. Both p99 values crossed the regression threshold. Write/retry rose from 29.268 to 35.816 ms; session lists rose from 13.685 to 15.866 ms. In that run, median throughput increased from 426 to 2,091 write/retry pairs per second and from 915 to 4,736 session lists per second. Deployments using shared cores and CPU quotas should retain this tail-latency result in their acceptance criteria. [Quota-only rounds](session-results.json)

A second three-round run assigned CPU 2 to the API, CPUs 3–4 to PostgreSQL and CPU 5 to the client and fixture. Both APIs kept their one-CPU quota. It used 4,096 samples per arm, route and round. Every paired p95 and p99 was lower in Go. Duration and CPU affinity both changed between experiments. [Pinned rounds](session-affinity-results.json)

| Route | Python p95 | Go p95 | Python p99 | Go p99 | Python operations/s | Go operations/s |
|---|---:|---:|---:|---:|---:|---:|
| Write plus receipt replay | 23.443 ms | 3.619 ms | 36.478 ms | 7.178 ms | 472 | 4,026 |
| Operator session list | 10.179 ms | 3.377 ms | 11.491 ms | 5.086 ms | 930 | 3,546 |

Pass `--scenarios write_replay sessions` to repeat the quota-only run. Add `--pinned --per-client 512` on a Docker VM with at least six cores to repeat the longer run.

## Operator capacity and controls

The capacity route authenticates the operator, reads the registered worker, current controls, memory reservations and the managed identity’s allowed model deployments from PostgreSQL, and fetches a fresh scheduler observation over authenticated HTTP. The client verifies that the six-slot window contains four busy slots, one belonging to the agent, and that both local and remote sessions may start. The controls route checks the reported worker ceiling, per-session memory and reserved memory. Before each trial the client submits a real worker heartbeat. Each of the three paired rounds measures 512 requests per route with CPU affinity and eight concurrent clients. [Individual rounds](capacity-results.json)

| Route | Python p95 | Go p95 | Python p99 | Go p99 | Python requests/s | Go requests/s |
|---|---:|---:|---:|---:|---:|---:|
| Capacity | 67.138 ms | 6.183 ms | 111.546 ms | 10.518 ms | 154 | 3,344 |
| Controls | 8.216 ms | 2.449 ms | 9.406 ms | 5.149 ms | 1,094 | 7,380 |

Repeat with `--pinned --scenarios capacity controls`. The scheduler fixture enables TCP_NODELAY, matching asyncio’s TCP transports. The initial comparison kept the Python HTTP fixture’s default Nagle setting. On that transport the persistent Go connection had a 41.969 ms median and a 43.275 ms p95, compared to Python’s 54.171 ms median and 82.569 ms p95. Pass `--delayed-acks` to repeat that experiment. [Initial paired rounds](capacity-delayed-ack-results.json)

The cross-runtime contract test also checks every scheduler payload from the existing Python capacity suites against the Go parser, including ownership-aware yielding and admission on both live and legacy data. Run `logos-agent/.venv/bin/python benchmarks/agent_worker_api/capacity_parity.py` from the repository root.

## Core cutover contracts

Run `logos-agent/.venv/bin/python benchmarks/agent_worker_api/route_coverage.py` from the repository root. It obtains the HTTP methods from FastAPI’s OpenAPI catalogue, sends unauthenticated requests to the native handler in process and compares the worker’s registered operation names with the native dispatcher. It prints every route or operation still missing. A protected route that runs anonymously fails this check. Separate functional and PostgreSQL tests exercise the supported operations with their real authorization and data contracts.

The reference aggregate image launched Uvicorn on port 8082. Both the dedicated Core image and the aggregate runner image now start the Go API on that port by default. The aggregate image also accepts the explicit worker, relay and egress commands used by digest-pinned deployments. Run `sh benchmarks/agent_worker_api/default_image.sh IMAGE` to verify its default process, HTTP health and clean shutdown.

### Repository trigger status

Three paired runs sent 4,096 authenticated `GET /triggers` requests per implementation and round. The replay verifies the account, queue counters, configured ceiling and idle polling state on every response. The Core used one dedicated CPU, PostgreSQL used two separate CPUs and the client another. Each request verified a signed operator token and queried PostgreSQL for active self-queued sessions.

| Implementation | p50 ms | p95 ms | p99 ms | Requests/s |
| --- | ---: | ---: | ---: | ---: |
| Python | 5.095 | 5.857 | 7.119 | 1,544 |
| Go | 0.544 | 1.421 | 3.824 | 11,571 |

Use the same comparison command with `--pinned --scenarios triggers --per-client 512 --rounds 3`. The round results and image identifiers are in [trigger-status-results.json](trigger-status-results.json).

### Production identity and historical artifacts

`release_check.py --baseline <python-fixture-image> --candidate <go-core-image>` starts a private Postgres and calls the running Core with a signed operator token and an enrolled worker identity. It checks a screenshot in a mode-0700 directory owned by UID 10001, refusal of a linked screenshot, a mode-0400 root-owned worker key, the native Docker probe and graceful SIGTERM exit. The container runs with a read-only root filesystem, no privilege escalation and only `DAC_OVERRIDE`. The production and development Compose deployments use UID 0 for this service. With `--user 65534:65534`, Docker gives the process an empty effective capability set and it cannot read the historical data.

The Go API contract test also compares the published OpenAPI schema with FastAPI. It exercises every HTTP method and worker operation on the running handler. The production image serves the interactive documentation and schema directly.
