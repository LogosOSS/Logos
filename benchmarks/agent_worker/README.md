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

To repeat the paired replay on ARM64, continue from the reference extraction above. For AMD64, build the corresponding Linux executable with `GOARCH=amd64`. Set `--cpus` to an available pair.

```sh
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go -C logos-agent/worker build -trimpath -o "$src/workspace-go" ./cmd/workspace
python3 benchmarks/agent_worker/compare_workspace.py --reference "$src/logos-agent/workspace" \
  --candidate "$src/workspace-go" --cpus 12,13 --rounds 35
```
