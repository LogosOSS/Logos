# GPU worker control-plane benchmark

The client connects to the worker through its authenticated Logos WebSocket. Both implementations launch the same simulated NVIDIA L40S and the same vLLM-compatible HTTP child from the reference nodesim image. The fixture validates the original worker and lane schemas during excluded warmups. It also checks worker and lane identities, each inference response, the status API, and lane removal. A separate simulation checks complete and cancelled vLLM calibrations. Docker tests also boot the published stage against a simulated engine installation and run both deployment health checks.

Each worker gets 2 CPUs and 1 GiB RAM. The orchestration peer runs on a separate pair of CPUs in a shared network namespace with no external interfaces. Model Hub access is offline. The reference runs the Python deployment entry point at `cfd5f149e`. The candidate executes the native Linux Go binary as PID 1 after the fixture initializes the virtual GPU. The image ID, native binary SHA-256, CPU placement and each round's resource readings are recorded with the results.

Each case uses three excluded warm-up batches and runs at one or eight simultaneous outstanding commands. Each run sends 800 timed requests for idle serial runtime status, 80 per other status case, and 160 per inference case. The client times each response at receipt, using the monotonic clock. Throughput divides the number of completed requests by the combined batch durations. Each worker also starts and removes one real simulated lane. CPU time and resident memory are read from `/proc/1` after the workload. CPU includes process startup and excludes the simulated vLLM child. Hardware, model generation speed, WAN latency, multi-GPU scheduling and Metal performance need separate measurements.

## Results

The original 80-request serial idle case showed a p99 increase from 26.43 to 46.76 ms. Concurrent health reads now share an outstanding driver query. [Initial comparison](results/initial-comparison.json) · [Initial samples](results/initial-samples.jsonl.gz)

The pre-release run still showed idle p99 rising from 29.02 to 36.06 ms. Each completed health check now refreshes GPU telemetry from the same live driver reading. The serial case uses 800 requests per round because nearest-rank p99 on 80 observations is the maximum. All comparisons use the same relative and absolute thresholds. [Pre-release comparison](results/pre-release-comparison.json) · [Pre-release samples](results/pre-release-samples.jsonl.gz)

Increasing the serial sample size resolved idle p99 independently of the single slowest request. The next comparison recorded loaded serial status p95 improving from 133.35 to 117.30 ms and p99 rising from 148.45 to 166.08 ms. A separate Docker build of that same source passed with loaded serial p99 of 239.62 versus 120.60 ms. The final release collects host health, model inventory, engine metrics and sleep state concurrently, and shares ongoing requests for the same lane lifecycle revision. [Source-build comparison](results/health-query-comparison.json) · [Source-build samples](results/health-query-samples.jsonl.gz) · [Docker-build comparison](results/health-query-release-comparison.json) · [Docker-build samples](results/health-query-release-samples.jsonl.gz)

All repeated workloads passed on the Docker-built release binary. The median full-run PID 1 CPU reading fell from 4.75 to 1.38 seconds. RSS fell from 71.11 to 16.13 MiB. [Per-round and median results](results/comparison.json) · [Individual response and batch timings](results/samples.jsonl.gz)

| Workload | p95, Python → Go (ms) | p99, Python → Go (ms) | Requests/s, Python → Go |
| --- | ---: | ---: | ---: |
| Idle runtime, 1 command | 28.87 → 28.74 | 45.36 → 34.45 | 40.8 → 39.7 |
| Idle runtime, 8 commands | 185.24 → 25.51 | 221.12 → 25.63 | 43.0 → 327.4 |
| Loaded lane inventory, 8 commands | 284.19 → 42.88 | 309.50 → 42.99 | 28.9 → 189.5 |
| Loaded runtime, 1 command | 139.40 → 46.00 | 172.94 → 56.04 | 8.2 → 22.9 |
| Loaded runtime, 8 commands | 424.97 → 46.66 | 454.08 → 46.87 | 19.2 → 183.1 |
| Inference, 1 command | 57.34 → 42.12 | 68.64 → 44.17 | 22.0 → 24.4 |
| Inference, 8 commands | 68.28 → 42.09 | 70.74 → 46.74 | 156.4 → 189.1 |

The calibration fixture checks the sequence of session and model events, a settings update during measurement, the resulting profile, retrieval of the probe log, and cancellation of a second active probe. Both workers produced the same 11 ordered events and measured a 41,461 MiB footprint on one simulated GPU at TP1. [Calibration results](results/calibration.json)

## Reproduction

Run these commands from the repository root with Python 3.11+ and Docker Buildx. Use disjoint CPU pairs available in the Docker VM. The recorded final run uses CPUs 6–7 for the orchestration peer and 8–9 for the worker. Set these variables to pairs available on your machine.

```sh
scratch=$(mktemp -d)
git worktree add --detach "$scratch/reference" cfd5f149ea230b58c5611e14ed18e03e98bdb9b6
docker build -t logos-worker-sim:reference -f "$scratch/reference/e2e/harness/nodesim/Dockerfile" "$scratch/reference"
docker buildx build --load --target go-worker --build-context python-worker=docker-image://logos-worker-sim:reference \
  -t logos-worker-sim:release -f logos-workernode/Dockerfile logos-workernode
docker run --rm --entrypoint cat logos-worker-sim:release /usr/local/bin/logos-worker > "$scratch/worker"
chmod 0755 "$scratch/worker"
bench=benchmarks/gpu_worker
fixture_cpus=6,7
worker_cpus=8,9
round=0
for implementation in python go go python python go; do
  round=$((round + 1))
  set --
  if [ "$implementation" = go ]; then set -- --candidate "$scratch/worker"; fi
  python3 "$bench/measure.py" --image logos-worker-sim:reference --fixture-cpus "$fixture_cpus" --worker-cpus "$worker_cpus" "$@" --output "$scratch/round-$round.json" || exit 1
done
python3 "$bench/summarize.py" --out "$scratch/results" "$scratch"/round-*.json
python3 "$bench/measure.py" --calibration --image logos-worker-sim:reference --output "$scratch/calibration-python.json"
python3 "$bench/measure.py" --calibration --image logos-worker-sim:reference --candidate "$scratch/worker" --output "$scratch/calibration-go.json"
```

The comparison applies the median of three per-implementation results, following the Python/Go, Go/Python, Python/Go sequence. It exits unsuccessfully if the median p95 or p99 rises by both 10% and 1 ms, or if throughput drops by more than 10%. Process startup and removal each have one observation per run and appear as point measurements. The threshold is evaluated on repeated status and inference requests.
