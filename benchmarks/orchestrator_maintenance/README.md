# GPU node maintenance

The node manager authenticates with its worker key, holds a lease, waits for tracked and worker-side requests to drain, and releases the worker. The replay starts each orchestrator against its own cloned E2E database on an isolated network. A real WebSocket reports a simulated GPU with two running requests and one queued request. Each arm must identify the sole replica, return all three in-flight requests, deny a second worker, and release the original worker idempotently.

The client sends four concurrent requests, 16 warm-ups and 256 timed requests per route in each round. Python/Go, Go/Python and Python/Go share the same two server CPUs and two separate client CPUs. A p95 or p99 increase exceeding both 10% and 1 ms, or a throughput loss above 10%, fails the gate.

| Route | Python p95 / p99 | Go p95 / p99 | Python → Go requests/s |
| --- | ---: | ---: | ---: |
| Renew the cordon | 3.49 / 4.92 ms | 1.82 / 2.97 ms | 1,201 → 2,177 |
| Poll drain status | 3.21 / 3.56 ms | 1.76 / 2.38 ms | 1,293 → 2,288 |

Both routes passed. The native tests also exercise concurrent grants, automatic expiry, the maximum lifetime, guarded administrator revocation, per-node report budgets, failure and retry of a local notification receiver, the trusted internal API, and exclusion of a booked lane from scheduling until the lease is released.

[Python baseline](results/before/results.json) · [Paired measurement and image digests](results/final/results.json) · [Raw samples](results/final/samples.json.gz)

```sh
python3 benchmarks/orchestrator_maintenance/replay.py --base "$BASE_SHA" \
  --python "$PYTHON_IMAGE" --candidate "$GO_IMAGE" --network "$INTERNAL_NETWORK" \
  --postgres "$E2E_DB_CONTAINER" --template "$E2E_TEMPLATE_DATABASE" --out /tmp/maintenance-results
```
