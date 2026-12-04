# Local Responses and Messages

Both comparisons send structured user input through the public controller HTTP endpoints, its authenticated WebSocket to a GPU worker, and the worker's HTTP connection to a simulated vLLM lane. Within each scenario the client alternates `/v1/` and `/openai/`. The reference mounts the original Python controller and worker sources from a single Git revision. The candidate runs the native controller image and the Docker-built native worker binary. Both use the same local lane fixture, which emits deterministic native Responses or Messages JSON and chunked SSE with provider usage. The measurement covers routing, wire protocol, streaming and settlement. Model decoding time on a GPU is outside the experiment.

Every response must echo its unique input. Streams must deliver both content fragments and the protocol-specific terminal event. Messages streams report input and output usage in different events. After each run the client checks PostgreSQL for one successful, cost-finalized entry per request, including warm-ups, with the expected caller, model, provider, nine prompt tokens and four completion tokens. Before warm-up, one extra Responses stream loses the private lane connection before HTTP headers. The replay requires the second dispatch to finish on that lane and the ledger to settle the public request exactly once. Each arm uses a fresh clone of the same migrated database.

The benchmark runs three alternating pairs (Python/Go, Go/Python, Python/Go), four concurrent clients, and 192 measured calls and six warm-ups for each of the four scenarios in each arm. It reports end-to-end p50/p95/p99, stream time to first content, and sustained requests/s. The gate flags median p95 or p99 that rises by both 10% and 1 ms, and throughput that drops by more than 10%.

Use the [warm-worker fixture](../gpu_worker/warm_inference/README.md#reproduction) to prepare the internal Docker network, database template, Python images, native controller image, GPU worker binary and AISim launcher. Run from the repository root with three disjoint CPU pairs available in your Docker engine. Use `--before --smoke` for the Python functional check, `--smoke` for Go, or omit both for all six arms.

```sh
python3 benchmarks/orchestrator_native_protocols/compare.py \
  --network "$INTERNAL_NETWORK" --db-container "$DB_CONTAINER" \
  --worker-image "$REFERENCE_WORKER_IMAGE" --orchestrator-image "$REFERENCE_ORCHESTRATOR_IMAGE" \
  --native-orchestrator "$GO_ORCHESTRATOR_IMAGE" --candidate "$WORKER_BINARY" --aisim "$AISIM_BINARY" \
  --controller-cpus 12,13 --worker-cpus 6,7 --client-cpus 8,9 --output "$RESULT_DIR"
```
