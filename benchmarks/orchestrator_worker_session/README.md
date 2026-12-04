# GPU worker status through the orchestrator

This HTTP replay reads the authenticated management views of a connected GPU worker. A local client uses the worker's shared key to obtain a single-use ticket, opens a WebSocket and publishes a fixed runtime. The orchestrator queries a PostgreSQL 17 database migrated by the repository's Liquibase changelog. Every admin request checks its HTTP status and the returned worker identity or device/lane data. A non-admin request must be denied. The synthetic node declares no capable models and has no active lanes.

Both service containers have two pinned CPUs and 2 GiB. The client runs on a separate pair of CPUs. Each of three paired rounds starts a fresh service of each kind, alternating order. Eight clients send eight warm-up reads and 256 timed reads per endpoint per arm. The gate flags p95 or p99 regressions exceeding both 1 ms and 10%, or throughput losses exceeding 10%. These results cover management reads with a connected worker. Inference, scheduling, calibration and database writes on status changes require separate workloads.

| Endpoint | Python p95 | Go p95 | Python p99 | Go p99 | Python / Go reads per second |
| --- | ---: | ---: | ---: | ---: | ---: |
| status | 4.918 ms | 3.928 ms | 6.555 ms | 5.231 ms | 1,495 / 2,080 |
| devices | 4.651 ms | 3.257 ms | 4.812 ms | 3.534 ms | 1,596 / 2,200 |
| lanes | 4.709 ms | 3.260 ms | 5.186 ms | 3.595 ms | 1,579 / 2,192 |

The gate passed for all three endpoint comparisons. After wiring the catalog writer, health views and scoped credentials into the real Go process, a second three-pair comparison measured status p95 5.840 → 3.360 ms, devices 5.273 → 3.320 ms and lanes 4.969 → 3.283 ms. The Python credential verifier authenticated tokens issued by both services, checked their key identities against the database, and rejected each token in the other scope. [Second comparison](results/with-catalog/results.json) · [Second samples](results/with-catalog/samples.json.gz) [Recorded rounds](results/results.json) · [Per-request samples](results/samples.json.gz)

To reproduce, build the Python orchestrator using its `e2e` target from the reference revision and the candidate with `docker build -f logos-orchestrator/go/Dockerfile .`. Start an isolated instance of the E2E database, `migrate` and `seed` services using `e2e/harness/stack/docker-compose.e2e.yaml`. Set `networks.e2e.internal: true` in the Compose override and omit host port bindings. Run the following against that disposable database:

```sh
docker exec -i "$DB_CONTAINER" psql -X -U postgres -d logosdb -v ON_ERROR_STOP=1 < benchmarks/orchestrator_worker_session/seed.sql
python3 benchmarks/orchestrator_worker_session/measure.py --base cfd5f149ea230b58c5611e14ed18e03e98bdb9b6 \
  --network "$INTERNAL_NETWORK" --python-image "$PYTHON_IMAGE" --go-image "$GO_IMAGE" \
  --cores 8,9 --client-cores 10,11 --output /tmp/orchestrator-worker-replay
```

The diagnostics replay adds three correctness checks before timing the reads. The active GPU appears online in the operator inventory, a timestamped probe event is persisted with its stages, and a live log is fetched from the same worker over its WebSocket. The client ran these checks against both processes in all six runs. Status, devices and lane p95 were respectively 5.554 → 3.388, 6.109 → 3.453 and 6.539 → 3.388 ms. [Diagnostics comparison](results/with-diagnostics/results.json) · [Request samples](results/with-diagnostics/samples.json.gz)

The registration contract creates a provider with an explicit third-party hardware privacy level, authenticates it with the issued secret and verifies the deployment inventory row. An ordinary developer key is denied and an unrecognized privacy level is rejected. Six fresh container runs exercised this contract alongside the diagnostics checks. [Registration comparison](results/registration/results.json) · [Request samples](results/registration/samples.json.gz)

The gateway context contract advertises two live lanes, compares the smallest and largest serving windows with the calibrated ceiling, and waits for their removal before measuring the original inventory. Both implementations returned 2,048 / 8,192 / 32,768 tokens for the seeded model. [Context comparison](results/context-windows/results.json) · [Request samples](results/context-windows/samples.json.gz)

The bootstrap replay creates a new worker in each process. Four simultaneous model-list imports and four simultaneous settings imports must each produce one successful write, revision 1, the requested model order and the matching capability conflict warning. The operator reads the committed list and the worker reads its filtered settings. [Configuration replay](results/worker-config/results.json) · [Request samples](results/worker-config/samples.json.gz)

The calibration contract creates a matching two-GPU snapshot from another node. Each service must adopt it once, annotate its shared origin, return the same profile when reserving calibration and unlink it when the node reports only one available GPU. The expected revision, footprint and staleness are checked against the database-backed APIs. [Calibration profile replay](results/calibration-profiles/results.json) · [Request samples](results/calibration-profiles/samples.json.gz)

The worker also reports a newly completed 117 MiB local calibration over its live socket. Both processes must store exactly one immutable measurement and push revision 1 with the measured footprint, local origin and valid calibration state back to the same worker. After the write, median p95 for status, devices and lanes was 5.090 → 2.957, 5.344 → 3.440 and 4.771 → 3.009 ms across three alternating pairs. [Profile synchronization replay](results/profile-echo/results.json) · [Request samples](results/profile-echo/samples.json.gz)

A simulated worker checks the parameters and return envelopes of apply, sleep, wake and reconfigure commands. Both orchestrators reject an ordinary key, an absent worker, a malformed request and an explicit worker refusal with the same status codes. Three paired rounds retained the management read performance. [Lane command replay](results/lane-commands/results.json) · [Request samples](results/lane-commands/samples.json.gz)
