# Dedicated agent-worker relay benchmark

The two model listeners carry sandbox inference requests to the core over HTTPS. The egress proxy carries allowed HTTPS tunnels. This experiment drives the production entry points of each service in Linux containers with two CPUs and 256 MiB RAM per service. The test uses synthetic worker credentials, a freshly generated private CA, and local peers. It measures worker transport without model generation, WAN latency or the core's database.

## Workloads

- For each local and cloud relay, the client alternates JSON and server-sent events on POST requests. The local path uses Chat Completions, the cloud path uses Messages and a session grant. The core checks the route, worker identity, authorization, query and request body. The client verifies the complete response, request ID and content type. A separate probe makes the upstream withhold its final event until the client has received the first event through the relay. The serial workload uses 160 requests. The concurrent workload uses 640 requests with eight clients. Each service starts fresh and receives 64 additional warm-up requests. Each measured stream has a fixed 3 ms inter-event pause.
- The egress proxy receives 160 denied CONNECTs across four clients, evenly split between missing authentication and authenticated sessions requesting an unlisted host. Next, 160 distinct sessions open allowed CONNECTs, each requiring a fresh grant from the synthetic runner over a Unix socket. Each of two transfer workloads fetches and byte-checks 2,048 objects of 512 KiB with four simultaneous requests, for 1 GiB per workload and round. The shared HTTP/2 transport multiplexes four streams on one CONNECT tunnel. The independent case uses four transports with one CONNECT tunnel each. The TLS origin returns the identity of the accepted socket, and the replay fails if the observed tunnel count or negotiated protocol differs from the requested topology. The 16 warm-up object transfers are excluded.
- To exercise the proxy's public-address requirement, its client, proxy, grant service and TLS object server share a Docker `--network none` namespace. A short-lived setup process with `NET_ADMIN` adds the fixture address to that namespace's loopback interface. The harness verifies that there is no external IPv4 route. The proxy runs read-only as UID 65534 with all capabilities dropped. Model replay uses an internal Docker bridge so it can also exercise the worker's named listener.

Use the current base and candidate on the same host. The three pairs alternate Python/Go, Go/Python and Python/Go. The JSON reports the median of three per-round values alongside each individual round, image IDs and limits. Latency uses nearest-rank percentiles. RSS is a post-workload process snapshot. CPU seconds per 1,000 requests are derived from Linux process user and system ticks, excluding the fixture. The transfer CPU cost is per 1,000 objects.

The client records both completion time and time to the first complete response event in microseconds. The SSE first-event aggregate includes streaming responses only. Each case must return its expected status and body before the request is counted. The comparison command exits unsuccessfully if the median p95 or p99 in Go exceeds Python by both 10% and 1 ms. The gate also fails if requests per second drops by more than 10%. CPU and RSS are reported for each workload.

For each download the JSONL sample records when the request started relative to the replay (`transfer.start_us`). Use this offset to align parallel requests. All other times are cumulative microseconds from that request's start.

| Field | Observation in the client |
| --- | --- |
| `transfer.headers_us` | Response headers available to the HTTP client |
| `first_us` | First nonempty body read returned to the caller |
| `transfer.filled_us` | The caller filled the 512 KiB buffer |
| `transfer.eof_us` | The final read confirmed the end of the stream |
| `total_us` | Status, content and request ID verified |

`transfer.first_bytes` gives the size of the first nonempty read. `transfer.reads` counts nonempty reads. The reader observes the existing buffer and read operations. To locate delays, select requests by total duration and subtract adjacent timestamps within each request. Earlier samples without `transfer` used the total duration for `first_us` on downloads. The latency checks still use `total_us` and the throughput check covers the entire replay.

## Egress comparison CPU placement

On the four-CPU Linux runners, the proxy has CPUs 2 and 3. The TLS origin and replay client run in the same isolated fixture container with CPUs 0 and 1. Use `--fixture-cpus 0,1 --isolate-peers --service-cpus 2,3` for both arms. The pinned fixture's `taskset` assigns CPU 0 to the origin and CPU 1 to the client before their Go runtimes start. Without this split, both Go processes can each schedule two processors on the same pair while the client measures end-to-end latency. The four concurrent requests, bytes per object, validation, alternating order and regression thresholds are identical.

To reproduce the shared-CPU measurements, omit `--isolate-peers` for **both** arms. Use a separate output directory for each placement. The summary rejects mixed CPU placements. Each set of measurements compares the two proxies on the same runner. Comparing absolute times across placements cannot establish a change in proxy speed.

## How the relay handles TCP traffic

The worker keeps the Core credential on the runner. Both versions use a session ID and token digest to ask the runner for an egress grant over its Unix socket. A grant expiry triggers another policy check even while a tunnel is busy. Revoking the grant closes both directions.

The Go relay forwards bytes read ahead during CONNECT before reading from the socket. On Linux a direct bulk transfer uses a 128 KiB buffer. After writing a short burst the relay may briefly yield to let TCP combine incoming segments. The size check allows two complete TLS records including framing. Small control messages, large reads and slow streams bypass the pause. The relay treats the contents as opaque bytes. A bounded queue handles transfers when all eight direct slots are busy.

## Reproduction

Use Docker on Linux or Docker Desktop, Go 1.26.11, Python and OpenSSL. Run from the repository root with the candidate checked out. Both images and the fixture must use the same native architecture. The example uses the CPU placement of the four-CPU CI runner. On smaller hosts omit all three placement flags for both versions.

```bash
set -euo pipefail
git fetch origin main
scratch=$(mktemp -d)
mkdir -p "$scratch/reference" "$scratch/candidate" "$scratch/rounds"
base=$(git rev-parse origin/main)
candidate=$(git rev-parse HEAD)
git archive "$base" logos-agent | tar -xf - -C "$scratch/reference"
git archive "$candidate" logos-agent/model-relay benchmarks/agent_model_relay | tar -xf - -C "$scratch/candidate"
printf '{"base":"%s","candidate":"%s"}\n' "$base" "$candidate" > "$scratch/revisions.json"
reference_image=$(docker build -q -f "$scratch/reference/logos-agent/Dockerfile" "$scratch/reference")
candidate_image=$(docker build -q "$scratch/candidate/logos-agent/model-relay")
bench="$scratch/candidate/benchmarks/agent_model_relay"
for pair in 'python 1' 'go 1' 'go 2' 'python 2' 'python 3' 'go 3'
do
  read -r arm round <<< "$pair"
  image=$reference_image
  if [[ $arm == go ]]
  then
    image=$candidate_image
  fi
  python3 "$bench/measure.py" --service models --arm "$arm" --image "$image" --round "$round" --out "$scratch/rounds"
  python3 "$bench/measure.py" --service egress --arm "$arm" --image "$image" --round "$round" --out "$scratch/rounds" \
    --fixture-cpus 0,1 --isolate-peers --service-cpus 2,3
done
python3 "$bench/summarize.py" "$scratch/rounds" "$scratch/report"
```

The benchmark removes its disposable containers and networks on exit. Keep the revision pair, raw samples and report together. To reproduce only the [worker egress CI comparison](../../.github/workflows/logos_benchmark-egress.yml), omit the model command and pass `--modes egress` to the summary.

## Reading the comparison

Use the `worker-egress-comparison-amd64` and `worker-egress-comparison-arm64` artifacts of the current run. Check `revisions.json` against both branch tips. For each architecture, inspect each round and the medians in `report/comparison.json`. Check shared and independent tunnels separately. For a slowdown, compare time to headers, first bytes, remaining reads and EOF with the corresponding CPU cost. A change to transfer pacing can improve one topology at the expense of the other.

The archived experimental implementations in `testdata/` are separate from the production copy loop. They are excluded from the paired comparison.
