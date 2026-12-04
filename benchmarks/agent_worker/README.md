# Dedicated worker and workspace replay

The reference is commit `cfd5f149ea230b58c5611e14ed18e03e98bdb9b6`. Both reference runs preceded the native implementation. `results/workspace-baseline.jsonl` and `results/worker-baseline.jsonl` contain the initial measurements for this workload on Linux ARM64, CPUs 12–13, with a two-CPU quota and 512 MiB of memory. Each process runs inside a read-only container with all capabilities dropped. The fixtures use loopback and temporary files. No host Docker socket is mounted.

The workspace replay exercises all five production phases in separate child processes. Each iteration starts with a fresh clone from a temporary bare Git repository. The fixed CLI fixture edits one file and emits 32 messages and authoritative usage. Snapshot and finalization perform their ordinary HTTPS account check, using a local CA and a loopback identity fixture. The replay verifies the comparison SHA, exact changed paths, tree, parent and published commit. The transfer never leaves the container. `ssh-trust` exercises the lock and `git ls-remote` against the local Git transport. It does not measure an SSH handshake. A fresh verification tree is supplied to finalization. Compiling a repository and running a model are outside the measured workload.

The daemon replay launches the real worker against an empty, simulated Docker engine and a credential-checking local HTTPS Core. It measures registration, readiness (including the real heartbeat interval), operator message and 64 KiB screenshot retrieval at concurrency eight, CPU, RSS and orderly unregistration. It does not measure a job executing on the host's Docker daemon.

```sh
ref=cfd5f149ea230b58c5611e14ed18e03e98bdb9b6
src=$(mktemp -d)
git archive "$ref" logos-agent | tar -x -C "$src"
docker build -f "$src/logos-agent/Dockerfile" -t logos-worker-python:reference "$src"
bench="$PWD/benchmarks/agent_worker"
docker run --rm --network none --add-host api.github.com:127.0.0.1 \
  --read-only --cap-drop=ALL --security-opt no-new-privileges --user 10001:10001 \
  --cpuset-cpus 12,13 --cpus 2 --memory 512m --tmpfs /tmp:exec,mode=1777 \
  --tmpfs /workspace:mode=1777 --tmpfs /logos:mode=1777 \
  -v "$src/logos-agent/workspace:/reference:ro" -v "$bench:/bench:ro" \
  --entrypoint python3 mcr.microsoft.com/playwright:v1.65.0-noble \
  /bench/workspace_replay.py --command 'python3 /reference/run_session.py' --rounds 11 --label python
docker run --rm --network none --read-only --cap-drop=ALL --security-opt no-new-privileges \
  --cpuset-cpus 12,13 --cpus 2 --memory 512m --tmpfs /tmp:mode=1777 \
  --tmpfs /run/logos-agent-worker:mode=1777 -v "$bench:/bench:ro" \
  --entrypoint python3 logos-worker-python:reference /bench/worker_replay.py \
  --command 'python3 -m app.worker' --batches 3 --label python
```

The workspace driver uses the native ARM64 Playwright Ubuntu image (`2528819732` bytes, Python 3.12.3, Git 2.43.0). Both implementations use its Git binary. The daemon reference uses the production agent Dockerfile (local image ID `538336afbac9`). Each workspace sample includes startup, child CPU and kernel-reported peak RSS in KiB. One complete warm-up is excluded. Worker reply time starts when Core dispatches the batch and ends when the reply is received and its exact bytes have been checked. The loopback peer runs beside the service on the same pair of CPUs for both variants.


## Native workspace result

Three alternating pairs used 35 complete sessions per implementation per run. Each started with an additional unmeasured session. Values are the median of the three run-level percentiles. RSS uses the phase process's Linux high-water mark, sampled while it runs, and excludes its Git/CLI children. CPU includes these children.

| Phase | Python p95, ms | Go p95, ms | Python p99, ms | Go p99, ms | Python / Go mean CPU, ms |
| --- | ---: | ---: | ---: | ---: | ---: |
| SSH trust, local Git transport | 50.77 | 8.80 | 59.50 | 14.78 | 41.20 / 4.46 |
| Prepare | 72.55 | 26.58 | 74.89 | 35.34 | 56.15 / 18.24 |
| Agent with fixture CLI | 56.62 | 9.10 | 58.18 | 13.20 | 43.33 / 4.02 |
| Snapshot | 77.66 | 39.26 | 81.35 | 40.69 | 64.34 / 28.67 |
| Finalize | 81.00 | 45.77 | 84.36 | 51.30 | 69.22 / 32.35 |

The gate rejects a median p95 or p99 increase exceeding both 1 ms and 10%, and a serial phase rate decrease above 10%. All five phases passed. Median peak RSS across phases ranged from 22.4 to 23.5 MiB for Python and 5.4 to 9.5 MiB for Go. [Per-run and aggregate results](results/workspace-comparison.json) · [Raw samples](results/workspace-samples.jsonl.gz)

The workspace with the installed CLI path and per-process reminder file repeated the same 1,050 measured phase invocations. All five p95, p99 and throughput gates passed. Median p95 for the agent phase was 74.95 ms with Python and 9.31 ms with Go. [Paired report](results/workspace-hardened-comparison.json) · [Raw samples](results/workspace-hardened-samples.jsonl.gz)

To repeat the paired replay on ARM64, continue from the reference extraction above. For AMD64, build the corresponding Linux executable with `GOARCH=amd64`. Set `--cpus` to an available pair.

```sh
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go -C logos-agent/worker build -trimpath -o "$src/workspace-go" ./cmd/workspace
python3 benchmarks/agent_worker/compare_workspace.py --reference "$src/logos-agent/workspace" \
  --candidate "$src/workspace-go" --cpus 12,13 --rounds 35
```

## Dedicated worker control connection

The revised pre-port baseline includes each authenticated store call, capacity read and cleanup poll. A loopback HTTPS fixture serves both implementations on an idle engine. Three alternating pairs each issued five batches of eight operator commands and checked every returned byte. The fixture accepts requests with a queue of 64 and flushes each response without a delayed ACK. The table shows medians of the three run-level measurements. The paired gate uses the same p95, p99 and throughput limits as the workspace replay.

| Operation | Python p95, ms | Go p95, ms | Python p99, ms | Go p99, ms |
| --- | ---: | ---: | ---: | ---: |
| Messages | 34.92 | 2.79 | 35.56 | 3.04 |
| Screenshot, 64 KiB | 27.08 | 2.98 | 33.66 | 3.18 |

Median batch throughput increased from 354 to 3,680 replies/s. Time from process start to registration fell from 1,358 to 7.69 ms. The first ready heartbeat arrived at 6,369 and 13.06 ms respectively. The Python worker waits for its next five-second heartbeat after startup. The Go worker reports readiness immediately after owner binding and recovery. Each process runs its own background loops, so readiness timing also affects total CPU across the replay. The observed process CPU was 1.72 and 0.03 seconds, and peak RSS was 89.3 and 12.6 MiB respectively. All latency and throughput gates passed. The measured workload includes an idle scheduler, heartbeat, operator commands and shutdown. It excludes repository compilation, GPU inference and the runtime of a job. [Final report](results/worker-comparison.json) · [Raw samples](results/worker-samples.jsonl.gz) · [Earlier candidate](results/worker-initial-comparison.json) · [Earlier samples](results/worker-initial-samples.jsonl.gz) · [Pre-port baseline](results/worker-protocol-baseline.jsonl)

The linked-repository candidate at `5f2ae6f8a` repeated the same three-pair control replay. Median p95 for messages was 33.31 ms in Python and 4.59 ms in Go. The 64 KiB screenshot measured 34.69 and 5.98 ms respectively. Throughput was 262 and 2,164 replies/s. All regression gates passed. [Paired report](results/worker-linked-comparison.json) · [Raw samples](results/worker-linked-samples.jsonl.gz)

The dedicated worker deployment starts the native worker included in its pinned runner image. Existing deployers invoking `python -m app.worker` execute the same installed binary. The standalone worker target is available with `docker build --target go-worker -f logos-agent/Dockerfile .`. The worker handles manually queued platform and linked-repository sessions, ordinary GitHub requests, read-only workflow analysis and registered offline package assessments. Core rechecks eligibility inside the claim transaction. The assessment agent runs without a repository credential or outbound grant. The inventory-only checkout starts with an empty local Git repository. An authorized dependency patch follows the ordinary snapshot, verification and publication protocol for its registered repository.

The process recovery fixture uses one network-disabled container. A local TLS Core and a Unix API double return a single assigned inventory session. The double checks the configured mounts, account, capabilities, networks and read-only root, then starts the real workspace command as a subprocess. The fixture kills the real worker during execution and starts it again with the same identity and runner state. It checks the original workspace PID, single execution, recorded usage, protected checkout proof, delivered evidence and child cleanup. The replay uses synthetic work and a fixture model. The real Docker mount and verifier scratch contracts are exercised separately in CI. [Recovery fixture](release_recovery.py)

```sh
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go -C logos-agent/worker build -trimpath -o "$src/worker-go" ./cmd/worker
python3 benchmarks/agent_worker/compare_worker.py --candidate "$src/worker-go" \
  --image logos-worker-python:reference --cpus 12,13 --batches 5
```


## Repository reply delivery

The real worker processes receive 20 assigned issue replies from the local HTTPS Core per run. A second local TLS service answers `api.github.com` over loopback. Ten issues already contain the expected marker from the authenticated account. All 20 also contain a matching marker from a different account. The peers check the exact comment body and model disclosure, each Core delivery acknowledgement and orderly worker shutdown. Each run must produce precisely ten comment writes. The initial reference run completed before the candidate was measured.

| Operation | Python p95, ms | Go p95, ms |
| --- | ---: | ---: |
| Deliver a new reply | 20.25 | 1.42 |
| Recognize an existing reply | 10.52 | 4.44 |

Across three alternating pairs, throughput increased from 102 to 933 completed sessions/s. Each duration runs from the authenticated session read to its confirmed delivery receipt. With ten samples per operation and run the nearest-rank p95 and p99 both equal that run's maximum. The harness also records each process's CPU time and peak RSS. [Paired report](results/followup-comparison.json) · [Raw samples](results/followup-samples.jsonl.gz) · [Initial Python reference](results/followup-baseline.jsonl)

```sh
python3 benchmarks/agent_worker/compare_followup.py --candidate "$src/worker-go" \
  --image logos-worker-python:reference --cpus 12,13
```

## Dedicated worker release

Both control workloads ran against the source selected for deployment at `79b894fae`. Each used three alternating pairs against the original Python runner, Linux ARM64 CPUs 12–13, with byte-for-byte response validation. The reports include the measured binary SHA-256 and the common runtime image ID.

| Workload | Python p95 | Go p95 |
| --- | ---: | ---: |
| Operator messages | 20.05 ms | 4.27 ms |
| 64 KiB screenshot | 22.08 ms | 5.09 ms |
| Deliver a new repository reply | 8.26 ms | 2.25 ms |
| Recognize a previously delivered reply | 7.42 ms | 4.03 ms |

The operator replay delivered 387 replies/s in Python and 2,244 in Go. CPU time fell from 1.84 to 0.06 seconds and peak RSS from 89.2 to 13.6 MiB. The repository replay delivered or reconciled 148 and 980 sessions/s respectively. All latency and throughput gates passed. [Operator report](results/release/worker-comparison.json) · [Operator samples](results/release/worker-samples.jsonl.gz) · [Repository report](results/release/followup-comparison.json) · [Repository samples](results/release/followup-samples.jsonl.gz)
