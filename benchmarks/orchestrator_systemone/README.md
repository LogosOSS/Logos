# SystemOne decision profiles

Each HTTP request asks three typed questions about a synthetic ticket. The controller compiles each question into an individually authorized completion. A real worker forwards each completion to the explicitly selected simulated LoRA adapter. The test verifies the probabilities, selected class, score, legend, token totals and separate PostgreSQL accounting entries. Both controller/worker pairs use the same local simulated engine. The benchmark measures the service path through an already loaded lane and excludes GPU decoding time.

| Median of three four-client runs | Python | Go |
| --- | ---: | ---: |
| Completed decision responses/s | 58.70 | 73.27 |
| End-to-end p50 | 60.28 ms | 50.48 ms |
| End-to-end p95 | 92.68 ms | 77.47 ms |
| End-to-end p99 | 112.89 ms | 82.95 ms |

Across six alternating arms, 210 responses produced exactly 630 per-question inference rows. Every row recorded 13 input tokens and one output token on the expected model, provider and caller. The configured latency and throughput gates passed. The Python-only reference preceded native measurements. [Initial HTTP measurement](results/http-before/results.json) · [Paired HTTP measurements](results/http/results.json) · [Raw observations](results/http/samples.json.gz)

Run the [native controller/worker replay](../orchestrator_native_protocols/README.md) with `--decision`. Use `--before` for an original-only run. The client adds one named model alias to its disposable database and the engine fixture accepts the LoRA model name set inside the controller. Probe credentials, alias and sample rows are confined to this database.

The original Python service also generated the [prompt and probability vectors](../../logos-orchestrator/go/systemone/testdata/reference.json). To repeat the equation-level CPU comparison, pass the path to a Python environment containing the original orchestrator dependencies.

```sh
python3 benchmarks/orchestrator_systemone/compare.py --python "$REFERENCE_PYTHON" --output /tmp/decision-cpu
```
