# Model selection on a warm GPU worker

The caller omits the model and sends a fresh streaming request through the public orchestrator. Each arm uses the same FP32 MiniLM model revision, a disposable PostgreSQL database, one granted model and a simulated GPU lane. A named direct call to the same lane measures the transport baseline. The client verifies nonempty content and reconciles the caller, model, provider, terminal status and token counts against PostgreSQL.

The initial Python run completed 450 calls. Three subsequent pairs ran in Python/Go, Go/Python and Python/Go order, using a fresh stack for each arm. Each arm settled 450 requests including warmup. The table shows medians of the per-arm measurements.

| Metric | Python | Go |
| --- | ---: | ---: |
| First content p95 | 31.36 ms | 20.44 ms |
| First content p99 | 45.45 ms | 27.39 ms |
| Completion p95 | 38.48 ms | 25.18 ms |
| Completion p99 | 53.92 ms | 35.06 ms |
| Throughput | 31.95 requests/s | 47.00 requests/s |
| Median time to first content added over direct | 17.17 ms | 8.81 ms |

Run the warm inference replay with `--resource --reference-model <python-model-directory>`. Use `--reference-only` for the separate initial run. The two results directories contain individual measurements, sample counts, image identities and the paired regression verdict.
