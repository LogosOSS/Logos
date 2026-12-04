# GPU worker control-plane benchmark

The client connects to the worker through its authenticated Logos WebSocket. Both implementations launch the same simulated NVIDIA L40S and the same vLLM-compatible HTTP child from the reference nodesim image. The fixture verifies worker and lane identities, each inference response, and lane removal. A separate simulation checks complete and cancelled vLLM calibrations.

Each worker gets 2 CPUs and 1 GiB RAM. The orchestration peer runs on a separate pair of CPUs in a shared network namespace with no external interfaces. Model Hub access is offline. The reference runs the Python deployment entry point at `cfd5f149e`. The candidate executes the native Linux Go binary as PID 1 after the fixture initializes the virtual GPU. The image ID, native binary SHA-256, CPU placement and each round's resource readings are recorded with the results.

Each case uses three excluded warm-up batches and runs at one or eight simultaneous outstanding commands. Every run sends 80 timed commands per status case and 160 per inference case. The client times each response at receipt, using the monotonic clock. Throughput divides the number of completed requests by the combined batch durations. Each worker also starts and removes one real simulated lane. CPU time and resident memory are read from `/proc/1` after the workload. CPU includes process startup and excludes the simulated vLLM child. Hardware, model generation speed, WAN latency, multi-GPU scheduling and Metal performance need separate measurements.

## Results

The first three paired rounds showed an idle serial `get_runtime` p99 increase from 26.43 to 46.76 ms. The candidate then merged overlapping live health reads and removed a duplicate GPU poll during startup. The p99 of an 80-request case is its slowest observation in each round. The runtime samples include a live invocation of the simulated NVIDIA utility. [Initial comparison](results/initial-comparison.json) · [Initial samples](results/initial-samples.jsonl.gz)

All repeated workloads passed the revised three-pair comparison. At eight simultaneous commands, loaded runtime status reached 60.9 requests/s and inference reached 178.8 requests/s. The median full-run PID 1 CPU reading fell from 4.31 to 1.16 seconds, and RSS fell from 71.19 to 16.36 MiB. The idle serial p99 varied between the two independent Python runs. [Per-round and median results](results/comparison.json) · [Individual response and batch timings](results/samples.jsonl.gz)

| Workload | p95, Python → Go (ms) | p99, Python → Go (ms) | Requests/s, Python → Go |
| --- | ---: | ---: | ---: |
| Idle runtime, 1 command | 29.11 → 24.97 | 50.92 → 35.06 | 40.3 → 44.7 |
| Idle runtime, 8 commands | 179.80 → 25.29 | 197.50 → 25.37 | 44.2 → 356.2 |
| Loaded lane inventory, 8 commands | 337.97 → 103.41 | 381.15 → 117.82 | 26.7 → 77.7 |
| Loaded runtime, 8 commands | 427.69 → 141.12 | 478.81 → 141.31 | 19.0 → 60.9 |
| Inference, 1 command | 63.03 → 46.03 | 67.95 → 47.47 | 21.6 → 23.2 |
| Inference, 8 commands | 51.59 → 45.92 | 70.13 → 47.62 | 161.9 → 178.8 |

The calibration fixture checks the sequence of session and model events, a settings update during measurement, the resulting profile, retrieval of the probe log, and cancellation of a second active probe. Both workers produced the same 11 ordered events and measured a 41,461 MiB footprint on one simulated GPU at TP1. [Calibration results](results/calibration.json)

## Reproduction

Run these commands from the repository root with Go 1.26, Python 3.11+ and Docker. Use disjoint CPU pairs available in the Docker VM. Defaults select CPUs 2–3 for the orchestration peer and 4–5 for the worker. Use `--fixture-cpus` and `--worker-cpus` to choose another layout.

```sh
scratch=$(mktemp -d)
git worktree add --detach "$scratch/reference" cfd5f149ea230b58c5611e14ed18e03e98bdb9b6
docker build -t logos-worker-sim:reference -f "$scratch/reference/e2e/harness/nodesim/Dockerfile" "$scratch/reference"
arch=$(docker run --rm --entrypoint uname logos-worker-sim:reference -m)
case "$arch" in aarch64) goarch=arm64;; x86_64) goarch=amd64;; *) exit 1;; esac
(cd logos-workernode/control && CGO_ENABLED=0 GOOS=linux GOARCH="$goarch" go build -trimpath -o "$scratch/worker" .)
bench=benchmarks/gpu_worker
round=0
for implementation in python go go python python go; do
  round=$((round + 1))
  set --
  if [ "$implementation" = go ]; then set -- --candidate "$scratch/worker"; fi
  python3 "$bench/measure.py" --image logos-worker-sim:reference "$@" --output "$scratch/round-$round.json" || exit 1
done
python3 "$bench/summarize.py" --out "$scratch/results" "$scratch"/round-*.json
python3 "$bench/measure.py" --calibration --image logos-worker-sim:reference --output "$scratch/calibration-python.json"
python3 "$bench/measure.py" --calibration --image logos-worker-sim:reference --candidate "$scratch/worker" --output "$scratch/calibration-go.json"
```

The comparison applies the median of three per-implementation results, following the Python/Go, Go/Python, Python/Go sequence. It exits unsuccessfully if the median p95 or p99 rises by both 10% and 1 ms, or if throughput drops by more than 10%. Process startup and removal each have one observation per run and appear as point measurements. The threshold is evaluated on repeated status and inference requests.
