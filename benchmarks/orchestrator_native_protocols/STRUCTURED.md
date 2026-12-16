# Structured model operations

The reference runs the Python controller and GPU worker at `cfd5f149ea230b58c5611e14ed18e03e98bdb9b6`. The candidate runs their Go replacements. A real WebSocket connects each controller to its worker. The worker sends HTTP requests to a deterministic local engine. The client checks the returned token IDs, decoded text, rankings, labels, embeddings and pooling vectors against its submitted inputs. The engine fixture uses byte encoding, token overlap and text length. These measurements cover the service processes and exclude trained model computation.

| Median of three paired runs at four clients | Python | Go |
| --- | ---: | ---: |
| Synchronous requests/s | 82.91 | 81.57 |
| Synchronous p95 / p99 | 50.31 / 56.76 ms | 50.01 / 57.93 ms |
| Completed async jobs/s | 57.70 | 70.12 |
| Job submission through result p95 / p99 | 99.95 / 105.75 ms | 61.56 / 66.38 ms |

The ten synchronous operations comprise v1 scoring and reranking, v2 embedding and reranking, and the six native vLLM operations. The two v1 operations also use the historical `/openai/` mirror. The four versioned operations have async routes. Each arm ran 64 measured and four warm-up calls of each kind. All 816 calls settled one successful usage row each. Synchronous throughput dropped 1.6%, synchronous p99 rose 2.1%, and async throughput rose 21.5%. All configured latency and throughput gates passed. [Paired report](results/structured/results.json) · [Raw samples](results/structured/samples.json.gz) · [Independent Python baseline](results/structured-before/results.json)

For the timed async comparison, both clients request `stream: true`. Both services buffer job output and return it through polling. Each arm also submits one ordinary JSON job without that flag. Each Python worker/controller pair returned a failed job and HTTP 500. The Python controller can pass a deferred `_PendingLog` to PostgreSQL as a log-entry ID on this path. All three native pairs produced the expected score. The extra probe is recorded separately from the timings and request counts. The raw report includes its HTTP status and final database state for each arm.

Run the [native protocol replay](README.md) with `--structured`. Pass `--before` to capture a separate original-only reference, and omit it to run Python/Go, Go/Python, Python/Go. The release report records source tree hashes, immutable image IDs, worker and simulator hashes and CPU sets.
