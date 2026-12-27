# Agent Docker health probes

The worker's ten-second heartbeat check previously imported the session supervisor and its dependencies in a new Python process. The Core check started Python to request the local health endpoint. The Go worker probe validates the same heartbeat file and thirty-second freshness window. The Core probe requires a 200 response from the same URL.

Both programs ran inside the ARM64 Python reference image at `cfd5f149e` with one CPU, 1 GiB RAM and an isolated network namespace. The fixture updates the heartbeat file and serves a local HTTP 200 on port 8082. The timer measures the actual check from process launch through exit in 21 samples after three warm-ups.

| Probe | Python median wall | Go median wall | Python p95 wall | Go p95 wall | Python median CPU | Go median CPU |
|---|---:|---:|---:|---:|---:|---:|
| Worker heartbeat | 1,251.20 ms | 8.09 ms | 1,576.01 ms | 26.63 ms | 1,246.80 ms | 3.45 ms |
| Agent Core HTTP | 123.14 ms | 4.47 ms | 128.77 ms | 8.05 ms | 121.67 ms | 2.45 ms |

Build the Python reference image as described in the [relay benchmark](README.md). Extract the Go probe from the runner build and pass it to the same reference container. The Python process running the measurements is outside each timed interval.

```sh
bench=benchmarks/agent_model_relay/health_probes.py
docker build --target model-relay -f logos-agent/Dockerfile -t logos-agent-probes:comparison .
scratch=$(mktemp -d)
cid=$(docker create logos-agent-probes:comparison)
docker cp "$cid:/agent-health" "$scratch/agent-health"
docker rm "$cid"
docker run --network=none --cpus=1 --memory=1g --rm -i --entrypoint python logos-relay-python:reference - < "$bench"
docker run --network=none --cpus=1 --memory=1g --rm -i --entrypoint python \
  --mount "type=bind,source=$scratch/agent-health,target=/candidate,readonly" \
  logos-relay-python:reference - --go-binary /candidate < "$bench"
```
