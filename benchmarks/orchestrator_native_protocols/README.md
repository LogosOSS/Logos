# Local Responses and Messages

Both comparisons send structured user input through the public controller HTTP endpoints, its authenticated WebSocket to a GPU worker, and the worker's HTTP connection to a simulated vLLM lane. Within each scenario the client alternates `/v1/` and `/openai/`. The reference mounts the original Python controller and worker sources from a single Git revision. The candidate runs the native controller image and the Docker-built native worker binary. Both use the same local lane fixture, which emits deterministic native Responses or Messages JSON and chunked SSE with provider usage. The measurement covers routing, wire protocol, streaming and settlement. Model decoding time on a GPU is outside the experiment.

Every response must echo its unique input. Streams must deliver both content fragments and the protocol-specific terminal event. Messages streams report input and output usage in different events. After each run the client checks PostgreSQL for one successful, cost-finalized entry per request, including warm-ups, with the expected caller, model, provider, nine prompt tokens and four completion tokens. Before warm-up, one extra Responses stream loses the private lane connection before HTTP headers. The replay requires the second dispatch to finish on that lane and the ledger to settle the public request exactly once. Each arm uses a fresh clone of the same migrated database.

The benchmark runs three alternating pairs (Python/Go, Go/Python, Python/Go), four concurrent clients, and 192 measured calls and six warm-ups for each of the four scenarios in each arm. It reports end-to-end p50/p95/p99, stream time to first content, and sustained requests/s. The gate flags median p95 or p99 that rises by both 10% and 1 ms, and throughput that drops by more than 10%.

## Results

All four scenarios passed the latency and throughput gates. The six runs settled 4,758 requests, including six single-charge recoveries after a dropped lane connection. The native controller and worker reduced the median tail latency in every scenario. Responses JSON throughput fell by 3.1%, within the 10% limit. [Per-round results and artifact identities](results/native-dialects/results.json) · [Per-request measurements](results/native-dialects/samples.json.gz)

| Four concurrent clients | Completion p95, Python → Go | Completion p99, Python → Go | Requests/s, Python → Go |
| --- | ---: | ---: | ---: |
| Messages JSON | 87.03 → 58.04 ms | 116.51 → 59.78 ms | 73.87 → 76.29 |
| Messages SSE | 91.79 → 53.67 ms | 97.05 → 61.63 ms | 62.39 → 79.01 |
| Responses JSON | 73.31 → 58.59 ms | 97.14 → 66.30 ms | 76.94 → 74.57 |
| Responses SSE | 109.22 → 57.41 ms | 125.56 → 58.95 ms | 53.36 → 74.91 |

The p95 time to first streamed content fell from 90.17 to 51.69 ms for Messages and from 108.65 to 54.18 ms for Responses. The lane generated fixed native events with no artificial per-token delay.

## Public audio

Run the same command with `--media` to exercise multipart transcription and translation and JSON-input speech synthesis. The fixture checks the uploaded bytes by digest, the returned media type and speech bytes, per-upload duration accounting and both logging levels. Three alternating Python/Go pairs settled all 1,170 requests, including 780 uploads metered at 2,051 ms each. [Paired results](results/audio-release/results.json) · [Raw samples and response digests](results/audio-release/samples.json.gz)

| Four concurrent clients | Completion p95, Python → Go | Completion p99, Python → Go | Requests/s, Python → Go |
| --- | ---: | ---: | ---: |
| Transcription | 85.70 → 86.22 ms | 95.65 → 90.35 ms | 60.38 → 59.95 |
| Translation | 139.49 → 80.79 ms | 180.73 → 85.50 ms | 55.97 → 61.68 |

Both multipart operations passed the existing latency and throughput gates. The released Python worker returned JSON on all 195 speech requests. Go returned the expected WAV bytes on all 195. The different outputs preclude a speech latency comparison.

A second hosted run repeated all six arms and 1,170 accounting checks. Transcription p95 was 65.67 → 65.46 ms. Translation p95 was 62.02 → 67.34 ms (+8.6%). Both multipart operations stayed within the original gates. Together the runs verified 390 exact Go WAV responses and 390 differing reference responses. Translation latency varied between runners. [Repeat results](results/audio-release-repeat/results.json) · [Repeat samples and response digests](results/audio-release-repeat/samples.json.gz)

## Reproduction

The release workflow measures the PR base against the candidate. A Go base uses the published controller for that commit and the worker built from its nodesim Dockerfile. A Python base still mounts the matching sources. Both arms use the same Python client image for database setup and requests. Reports label the arms `reference` and `candidate`.

Use the [warm-worker fixture](../gpu_worker/warm_inference/README.md#reproduction) to prepare the internal Docker network, database template, Python images, native controller image, GPU worker binary and AISim launcher. Run from the repository root with three disjoint CPU pairs available in your Docker engine. Use `--before --smoke` for the reference functional check, `--smoke` for the candidate, or omit both for all six arms. Set `CLIENT_IMAGE` to the Python fixture from `prepare.sh` and pull it before launching the comparison.

```sh
python3 benchmarks/orchestrator_native_protocols/compare.py \
  --client-image "$CLIENT_IMAGE" --network "$INTERNAL_NETWORK" --db-container "$DB_CONTAINER" \
  --worker-image "$REFERENCE_WORKER_IMAGE" --orchestrator-image "$REFERENCE_ORCHESTRATOR_IMAGE" \
  --native-orchestrator "$GO_ORCHESTRATOR_IMAGE" --candidate "$WORKER_BINARY" --aisim "$AISIM_BINARY" \
  --controller-cpus 12,13 --worker-cpus 6,7 --client-cpus 8,9 --output "$RESULT_DIR"
```
