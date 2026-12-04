# Node manager container benchmark

This benchmark runs the published `node-manager` CLI and daemon in the Python and Go production images. Each image gets one CPU, 256 MiB of memory, a private tmpfs for deployment state, and a read-only root filesystem. A local Docker-command fixture answers the daemon's startup version queries. No network, Docker socket or GPU is required inside the containers.

A round starts a fresh daemon, times the first heartbeat and reads idle RSS from `/proc/<pid>/status` after 250 ms. It stops the daemon, submits one deployment order, reads its JSON status and checks the heartbeat with `ping`. The driver validates the queued order's ID and release tag. Each of four blocks starts with two warmups, followed by 12 measured rounds. The Python, Go, Go, Python order yields 24 samples per image. The p95 regression gate requires both a relative increase of more than 10% and an absolute increase of more than 1 ms (1 MiB for RSS).

## Reproduce

Run from the repository root with Git, Go, Python 3 and a local Linux Docker engine or Docker Desktop. Both images must use the same platform.

```bash
base=$(mktemp -d)
git archive cfd5f149ea230b58c5611e14ed18e03e98bdb9b6 | tar -x -C "$base"
docker build -f "$base/logos-node-manager/Dockerfile" -t logos-node-manager-perf:python "$base"
docker build -f logos-node-manager/Dockerfile -t logos-node-manager-perf:go .
python3 benchmarks/node_manager/measure.py \
  --python-image logos-node-manager-perf:python --go-image logos-node-manager-perf:go \
  --output /tmp/node-manager-performance.json
```

## Results

The [raw results](results.json) include every observation, image ID, uncompressed image size and Docker engine version. The recorded run used Linux/arm64 on Docker 29.9.1.

| Metric | Python p50 | Go p50 | Python p95 | Go p95 |
| --- | ---: | ---: | ---: | ---: |
| Submit deployment | 273.83 ms | 1.90 ms | 309.63 ms | 4.14 ms |
| Read JSON status | 247.92 ms | 1.60 ms | 299.37 ms | 3.79 ms |
| Health check | 245.14 ms | 1.37 ms | 276.73 ms | 2.88 ms |
| First daemon heartbeat | 246.85 ms | 1.86 ms | 323.75 ms | 3.83 ms |
| Idle daemon RSS | 30,400 KiB | 9,292 KiB | 30,404 KiB | 9,364 KiB |

The Python image occupied 208,400,900 bytes and the Go image occupied 82,816,679 bytes. All five p95 comparisons passed. Download and extraction times, GPU serving and the configured Docker stability windows are outside the measured workload. The real-Docker [smoke suite](../../logos-node-manager/tests/smoke/run-smoke.sh) verifies deployment and rollback separately.
