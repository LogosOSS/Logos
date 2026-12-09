# Streaming inference on a warm GPU worker

The experiment changes the GPU worker control process. Both arms run the reference Python orchestrator, its scheduling and billing code, PostgreSQL, the same Rust AISim lane executable and the same four-token request. Each round creates a new database from a common Liquibase-migrated template. Through the public API, every request must deliver four content tokens, a usage record and the terminal SSE event. After streaming, the client queries PostgreSQL and requires a successful, cost-finalized entry against the expected caller, model and provider for every Logos request, including warm-ups.

Each arm runs three times in Python/Go, Go/Python, Python/Go order. The client warms each route with 50 serial requests and then alternates four batches of 100 routed requests and 50 direct calls to the very same lane. Latency starts when the client sends the request. First content ignores headers and empty role deltas. Completion includes the final stream event and the end of the HTTP body. Per-round throughput uses each measured block's elapsed time. The gate flags p95 or p99 first-content or completion latency rising by both 10% and 1 ms, or serial routed throughput falling by more than 10%. Each comparison uses the median of three rounds. Direct measurements and per-round differences document simulator variability.

## Results

In three matched pairs, 2,700 routed streams (including warm-ups) settled under the expected key, provider and model. All quality gates passed. The direct serial throughput of the simulator was 101.68 requests/s in the Python arm and 100.62 in the Go arm.

| Routed measurement | Python worker | Go worker |
| --- | ---: | ---: |
| First content, p50 | 17.81 ms | 16.14 ms |
| First content, p95 | 29.09 ms | 22.89 ms |
| First content, p99 | 47.26 ms | 28.75 ms |
| Completion, p95 | 39.58 ms | 31.04 ms |
| Completion, p99 | 59.33 ms | 37.90 ms |
| Serial throughput | 37.65 requests/s | 43.48 requests/s |
| Added first-content time over direct, p50 / p95 | 10.98 / 21.34 ms | 9.53 / 15.35 ms |

[Runs and artifact digests](results/results.json) · [Per-request measurements](results/samples.json.gz)

The release binary at SHA-256 `9d0ebeb801702da013a54c4bac0ed588d57a524cb4fdfc2e8e0c536c38a3f744` went through the same six fresh container runs. The client verified another 2,700 routed streams and their accounting entries. Median first-content p95/p99 was 28.28/42.86 → 19.18/23.89 ms, completion p95/p99 was 36.91/48.47 → 24.27/28.76 ms and routed throughput was 40.22 → 49.04 requests/s. The first pair showed higher Go latency (p95 20.48 → 44.01 ms), while the other two favored Go. Direct lane throughput was 98.04 → 95.80 requests/s across the three pairs. [Release rounds and artifact digests](results/release/results.json) · [Per-request measurements](results/release/samples.json.gz)

## Reproduction

Build the reference worker simulator, native worker and isolated E2E database using the instructions in the [worker benchmark](../README.md) and [orchestrator replay](../../orchestrator_worker_session/README.md). Use a PostgreSQL container reachable as `logos-db` and the baseline orchestrator's E2E image. The benchmark mounts the original orchestrator application from the named Git revision. To build the Linux simulator executable, export the repository's scratch AISim image. With the reference database migrated and seeded, prepare the template once.

```sh
docker build --output "type=local,dest=$scratch/aisim" benchmarks/aisim
docker exec "$DB_CONTAINER" createdb -U postgres --template logosdb logos_migration_inference
docker run --rm --network "$INTERNAL_NETWORK" \
  -e LOGOS_DB_URL=postgresql://postgres:root@logos-db:5432/logos_migration_inference \
  -e PYTHONPATH=/app/src:/fixture -v "$PWD/e2e:/fixture:ro" \
  -v "$PWD/benchmarks/gpu_worker/warm_inference/seed.py:/seed.py:ro" \
  --entrypoint python "$ORCHESTRATOR_IMAGE" /seed.py
python3 benchmarks/gpu_worker/warm_inference/measure.py \
  --base cfd5f149ea230b58c5611e14ed18e03e98bdb9b6 --network "$INTERNAL_NETWORK" \
  --db-container "$DB_CONTAINER" --worker-image "$REFERENCE_WORKER_IMAGE" \
  --orchestrator-image "$ORCHESTRATOR_IMAGE" --candidate "$scratch/worker" \
  --aisim "$scratch/aisim/logos-aisim-lane" --output "$scratch/results" \
  --controller-cpus 12,13 --worker-cpus 6,7 --client-cpus 8,9
```

Choose three disjoint CPU pairs available in your Docker engine. Worker and simulator share the worker pair. Add `--smoke` to validate the native arm using six routed requests before the full run. Each run removes its own transient containers and database. These results cover a warmed, simulated lane and serial streaming requests.

## Fully native worker inventory

With `--inventory --native-orchestrator "$GO_ORCHESTRATOR_IMAGE"` the Python arm runs the reference orchestrator and worker. The Go arm runs both native services. They authenticate, import their configuration, fetch the five seeded model profiles and establish a live WebSocket. The client checks model identity and profile presence on every authorized request and verifies that a developer key cannot read the operator inventory. Three pairs each use 400 checked requests per arm, at up to eight in flight, plus 50 excluded warm-ups. For this comparison the controller used CPUs 12–13, the worker 0–1 and the client 10–11.

| Live operator inventory | Python | Go |
| --- | ---: | ---: |
| p50 | 6.27 ms | 2.82 ms |
| p95 | 9.14 ms | 4.47 ms |
| p99 | 10.52 ms | 9.49 ms |
| Reads/s | 875 | 1,634 |

[Matched native stack comparison](results/native-inventory/results.json) · [Individual reads](results/native-inventory/samples.json.gz)

## Public model catalog

With `--catalog --native-orchestrator "$GO_ORCHESTRATOR_IMAGE"`, both stacks start and authenticate a worker with five measured models. An ordinary developer lists each canonical model and a stored alias. The replay verifies alias and replica-lane retrieval, OpenAI metadata, Anthropic cursors, hidden model name collisions for administrators, unknown-model errors and unauthenticated requests. Each process has its own disposable clone of the same PostgreSQL fixture. The Go arm runs the deployed GPU worker binary.

| GET /v1/models, eight clients | Python | Go |
| --- | ---: | ---: |
| p50 | 10.74 ms | 4.04 ms |
| p95 | 20.30 ms | 5.37 ms |
| p99 | 22.61 ms | 12.60 ms |
| Reads/s | 379 | 1,394 |

Three alternating pairs each issued 400 timed requests and 50 warm-ups per arm. [Per-round results](results/public-catalog/results.json) · [Individual reads](results/public-catalog/samples.json.gz)

## Fully native warm streaming

Run the streaming replay with `--native-orchestrator "$GO_ORCHESTRATOR_IMAGE"` to exercise public OpenAI chat completions with both the orchestrator and GPU worker changed together. Three alternating Python/Go pairs ran 400 measured serial calls and 50 warm-ups per arm per pair. All 2,700 routed calls delivered four incremental content events. The database check matched each request to its caller, provider and model and verified positive prompt usage and exactly four completion tokens. A direct AISim request provided the reference for time to first content.

| Metric | Python | Go |
| --- | ---: | ---: |
| Time to first content, p50 / p95 / p99 | 16.94 / 25.92 / 40.29 ms | 11.89 / 16.45 / 20.63 ms |
| Stream completion, p95 / p99 | 35.05 / 50.44 ms | 23.22 / 26.79 ms |
| Added time to first content over the direct lane, p50 | 10.22 ms | 4.95 ms |
| Routed requests per second | 40.93 | 57.51 |

The named local model was already loaded. The measurements cover transport, warm-lane admission and database accounting. [Per-round results and image digests](results/native-stream/results.json) · [Per-request measurements](results/native-stream/samples.json.gz)

The scoped agent credential sees models on unreserved local workers. An extra replay compared a model with no developer grant, toggled the provider reservation and revoked the credential's backing identity after issuance. All six stacks passed, with 2,400 measured developer catalog reads at p95 30.69 → 6.54 ms. [Per-round results](results/agent-grants/results.json) · [Samples](results/agent-grants/samples.json.gz)

## Orchestrator Batch API

Run `--batch-gateway "$GATEWAY_IMAGE"` with the orchestrator and database arguments above. The workload requires no GPU worker. On the Go arm the orchestrator authenticates ordinary and batch-scoped credentials and relays the original request to the same gateway batch implementation used by the public endpoint. Both arms include the same gateway, CPU affinity, database schema and seed. The gateway and orchestrator share two CPUs. The client uses a separate pair.

Before the timed reads, the client checks file and batch ownership under all four API prefixes and verifies rejection of another owner's object. Three paired rounds each read 400 owned objects per arm through alternating file and batch lists, eight requests at a time. Median p95/p99 was 37.26/52.39 → 4.85/13.36 ms and throughput was 249 → 1,576 requests/s. [Initial Python measurement](results/batch/before/results.json) · [Paired results](results/batch/paired/results.json) · [Timing samples](results/batch/paired/samples.json.gz)

## Loading and waking a model on demand

Add `--cold --clients 3` and the native orchestrator image to the replay command. Three concurrent callers request Gemma on an empty simulated GPU worker. Once all three streams finish, the client sleeps the lane, waits for the worker to report it sleeping, and issues three more requests. It checks the lane ID, four generated tokens per stream, and each PostgreSQL usage record. Every arm starts with a fresh worker, controller and database clone.

| Median across three paired rounds | Python | Go |
| --- | ---: | ---: |
| First content after cold load, p50 / p95 | 18.590 / 18.590 s | 10.633 / 10.641 s |
| Stream complete after cold load, p95 | 18.607 s | 10.647 s |
| First content after wake, p50 / p95 | 60.139 / 60.139 s | 0.281 / 0.282 s |
| Stream complete after wake, p95 | 60.152 s | 0.288 s |

All 36 streams passed. Three AB/BA/AB pairs used the same AISim binary, simulated GPU timing and disjoint CPU sets for the client, controller and worker. The simulator reports 256 GiB of available host RAM so the placement checks can admit the measured model. The replay measures the controller, worker and simulated engine together. The original Python-only run also repeated three cycles inside a single process, with a different AISim binary. The table uses only the alternating fresh-process pairs. [Paired image digests and quantiles](results/cold-native/results.json) · [Individual streams and lane IDs](results/cold-native/samples.json.gz) · [Original Python run](results/cold-before/results.json)

### Switching models on an occupied GPU

With `--switch --clients 3`, three callers first load Gemma 3 4B, switch to Gemma 3 12B, then request the 4B model again on one simulated L40S. The client checks the returned model and stream completion for each caller, waits for the requested model to be the only one serving and checks the corresponding PostgreSQL usage entries. Three AB/BA/AB pairs produced 54 successful requests. The candidate runs Go for both the orchestrator and GPU control. The historical arm uses both Python services at `cfd5f149e`. Both sides use the same AISim binary and GPU timing.

| Elapsed time in seconds | Python p50 / p95 | Go p50 / p95 |
| --- | ---: | ---: |
| 4B to 12B, first content | 29.958 / 29.958 | 24.042 / 24.043 |
| 4B to 12B, stream complete | 29.982 / 29.983 | 24.060 / 24.060 |
| 12B to 4B, first content | 14.617 / 14.617 | 5.574 / 5.574 |
| 12B to 4B, stream complete | 14.634 / 14.638 | 5.581 / 5.581 |

The table shows medians of the three per-arm quantiles. The p50, p95 and p99 checks for first content and completion passed in both directions. [Paired image digests, quantiles and gate](results/switch-native/results.json) · [Per-request measurements and lane states](results/switch-native/samples.json.gz) · [Original Python run](results/switch-before/results.json)

## HTTPS cloud inference

Eight concurrent clients submitted named chat requests to a deterministic local HTTPS provider that validates its credential, selected model and prompt. The Python and Go services each used a fresh database and the same provider binary. Both arms trusted the fixture certificate. The Go controller used the production gateway image. A separate Python run preceded three alternating pairs. Each arm checked all 400 timed requests and 50 warm-ups against the caller, model, provider, eight input tokens, four output tokens and billing-only log policy.

| End-to-end measurement | Python | Go |
| --- | ---: | ---: |
| Median p50 | 60.95 ms | 9.45 ms |
| Median p95 | 78.38 ms | 17.43 ms |
| Median p99 | 93.12 ms | 29.95 ms |
| Median throughput | 118.57 req/s | 629.34 req/s |

Each arm also sent one request without a client-selected model. Go supplied the selected model to the provider in all three runs. Python omitted it in all three, and the fixture returned HTTP 422. These six probes were outside the timed sample. The database contained 2,703 successes and three expected errors across the six arms. The timings cover the service path with a local TLS peer. [Python reference](results/cloud/before/results.json) · [Paired runs and image identities](results/cloud/paired/results.json) · [Per-request samples](results/cloud/paired/samples.json.gz)

For this workload, pass `--cloud-peer` with the Linux binary built from `benchmarks/gateway_replay/cmd/upstream`, `--batch-gateway` with the production gateway image, and `--reference-model` with the reference classifier directory to `measure.py`. Start with `--reference-only`, then run all six arms against the same network and database template.
