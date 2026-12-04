# Dedicated worker and workspace replay

The reference is commit `cfd5f149ea230b58c5611e14ed18e03e98bdb9b6`. Both reference runs preceded the native implementation. `results/workspace-baseline.jsonl` and `results/worker-baseline.jsonl` contain the initial measurements for this workload on Linux ARM64, CPUs 12–13, with a two-CPU quota and 512 MiB of memory. Each process runs inside a read-only container with all capabilities dropped. The fixtures use loopback and temporary files. No host Docker socket is mounted.

The workspace replay exercises all five production phases in separate child processes. Each iteration starts with a fresh clone from a temporary bare Git repository. The fixed CLI fixture edits one file and emits 32 messages and authoritative usage. Snapshot and finalization perform their ordinary HTTPS account check, using a local CA and a loopback identity fixture. The replay verifies the comparison SHA, exact changed paths, tree, parent and published commit. The transfer never leaves the container. `ssh-trust` exercises the lock and `git ls-remote` against the local Git transport. It does not measure an SSH handshake. A fresh verification tree is supplied to finalization. Compiling a repository and running a model are outside the measured workload.

The daemon replay launches the real worker against an empty, simulated Docker engine and a credential-checking local HTTPS Core. It measures registration, readiness (including the real heartbeat interval), operator message and 64 KiB screenshot retrieval at concurrency eight, CPU, RSS and orderly unregistration. It does not measure a job executing on the host's Docker daemon.

```sh
ref=cfd5f149ea230b58c5611e14ed18e03e98bdb9b6
src=$(mktemp -d)
git archive "$ref" logos-agent | tar -x -C "$src"
docker build -t logos-worker-python:reference "$src/logos-agent"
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
