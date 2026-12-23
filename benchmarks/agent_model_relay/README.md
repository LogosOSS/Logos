# Dedicated agent-worker relay benchmark

The two model listeners carry sandbox inference requests to the core over HTTPS. The egress proxy carries allowed HTTPS tunnels. This experiment drives the production entry points of each service in Linux containers with two CPUs and 256 MiB RAM per service. The test uses synthetic worker credentials, a freshly generated private CA, and local peers. It measures worker transport without model generation, WAN latency or the core's database.

## Workloads

- For each local and cloud relay, the client alternates JSON and server-sent events on POST requests. The local path uses Chat Completions, the cloud path uses Messages and a session grant. The core checks the route, worker identity, authorization, query and request body. The client verifies the complete response, request ID and content type. A separate probe makes the upstream withhold its final event until the client has received the first event through the relay. The serial workload uses 160 requests. The concurrent workload uses 640 requests with eight clients. Each service starts fresh and receives 64 additional warm-up requests. Each measured stream has a fixed 3 ms inter-event pause.
- The egress proxy receives 160 denied CONNECTs across four clients, evenly split between missing authentication and authenticated sessions requesting an unlisted host. Next, 160 distinct sessions open allowed CONNECTs, each requiring a fresh grant from the synthetic HTTPS core. Each of two transfer workloads fetches and byte-checks 2,048 objects of 512 KiB with four simultaneous requests, for 1 GiB per workload and round. The shared HTTP/2 transport multiplexes four streams on one CONNECT tunnel. The independent case uses four transports with one CONNECT tunnel each. The TLS origin returns the identity of the accepted socket, and the replay fails if the observed tunnel count or negotiated protocol differs from the requested topology. The 16 warm-up object transfers are excluded.
- To exercise the proxy's public-address requirement, its client, proxy, grant service and TLS object server share a Docker `--network none` namespace. A short-lived setup process with `NET_ADMIN` adds the fixture address to that namespace's loopback interface. The harness verifies that there is no external IPv4 route. The proxy runs read-only as UID 65534 with all capabilities dropped. Model replay uses an internal Docker bridge so it can also exercise the worker's named listener.

The original Python reference was built from commit `cfd5f149ea230b58c5611e14ed18e03e98bdb9b6`. Round zero captured its behavior before the first Go timing. Later paired comparisons alternate Python/Go, Go/Python and Python/Go. The JSON reports the median of three per-round values alongside each individual round, image IDs and limits. Latency uses nearest-rank percentiles. RSS is a post-workload process snapshot. CPU seconds per 1,000 requests are derived from Linux process user and system ticks, excluding the fixture. The transfer CPU cost is per 1,000 objects.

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

## Measured results

The initial integrated build regressed bulk egress p99 from 13.471 to 26.305 ms on 128 MiB transfer rounds. It delivered 816.37 MiB/s against Python's 949.20 MiB/s. The subsequent Go build uses Linux TCP splice. The final transfer replay increased each round to 1 GiB and reused a preallocated verification buffer in each client. The egress service used Docker VM cores 4–5 and the fixture cores 2–3. Each still had the same two-core quota. Model relay comparisons used the two-core quota without CPU affinity. [Initial comparison](results/initial-comparison.json) · [Initial samples](results/initial-samples.jsonl.gz)

| Workload | Completion p95, Python → Go | Completion p99, Python → Go | Requests/s, Python → Go |
| --- | ---: | ---: | ---: |
| Local model, serial | 11.169 → 4.160 ms | 16.632 → 5.199 ms | 155 → 448 |
| Local model, 8 clients | 21.338 → 4.593 ms | 26.343 → 4.846 ms | 460 → 1,945 |
| Cloud model, serial | 7.504 → 4.139 ms | 11.933 → 4.639 ms | 188 → 447 |
| Cloud model, 8 clients | 19.150 → 4.517 ms | 21.173 → 4.902 ms | 478 → 1,946 |
| Denied CONNECT | 6.332 → 0.542 ms | 8.352 → 1.892 ms | 687 → 7,546 |
| Fresh allowed CONNECT | 11.939 → 1.626 ms | 18.414 → 2.735 ms | 415 → 3,994 |
| 512 KiB object on existing tunnel | 2.096 → 2.538 ms | 2.759 → 3.605 ms | 3,010 → 2,605 |

**The throughput gate fails for sustained TLS transfers.** Python achieved 1,542, 1,505 and 1,500 MiB/s across the three rounds. Go achieved 1,230, 1,325 and 1,303 MiB/s, a 13.5% drop in the median. Go used 0.278 CPU seconds per 1,000 objects versus 0.298 for Python, and 14.54 MiB RSS versus 81.80 MiB. A subsequent run instrumented the TLS origin and confirmed that the shared HTTP/2 transport multiplexed four streams on one CONNECT tunnel. Every model response, tunnel admission and transferred object passed the contract checks. [Per-round and median results](results/comparison.json) · [Individual request timings](results/samples.jsonl.gz)

A final trial substituted a reusable 256 KiB userspace copy buffer for Linux splice on the same isolated CPU pairs. Python achieved 1,439, 1,321 and 1,393 MiB/s. Go achieved 1,314, 1,198 and 1,266 MiB/s. The buffered variant reduced median throughput by 9.1% and raised p99 from 2.986 to 4.124 ms, triggering the latency gate. Both copy implementations reduced throughput across all three fixed-CPU pairs. [Buffered comparison](results/buffered-comparison.json) · [Buffered samples](results/buffered-samples.jsonl.gz)

### Verified HTTP/2 tunnel counts

A diagnostic run found 239,742 outgoing TCP segments in the isolated namespace during the reference transfer and 317,886 with Go's standard TCP splice. The follow-up candidate accumulated immediately available data in a kernel pipe of up to 256 KiB and marked intermediate 64 KiB writes with `SPLICE_F_MORE`. The client verified HTTP/2 and the origin-side socket for every object. The three pairs ran serially on exclusive cores in Python/Go, Go/Python and Python/Go order.

| Transfer per arm and round | Objects per tunnel | Throughput, Python → Go | p95, Python → Go | p99, Python → Go |
| --- | ---: | ---: | ---: | ---: |
| Four concurrent streams on one CONNECT | 2,048 | 1,522.26 → 1,235.59 MiB/s (−18.8%) | 2.170 → 2.676 ms | 2.666 → 3.575 ms |
| Four independent CONNECT tunnels | 512 each | 1,880.93 → 1,542.50 MiB/s (−18.0%) | 3.667 → 3.888 ms | 4.739 → 4.703 ms |

Both transfer workloads missed the throughput gate in all three pairs. Denied CONNECT throughput rose from 670 to 6,638 requests/s, and allowed CONNECT throughput from 404 to 4,203 requests/s. The dedicated worker used Python at the time of this measurement. [Complete topology comparison](results/egress-topology-comparison.json) · [Request samples](results/egress-topology-samples.jsonl.gz)

### Socket and event-loop comparison

A separate instrumented 1 GiB run per topology recorded matching send buffer sizes (2,626,560 bytes), TCP maximum segment sizes and enabled `TCP_NODELAY` in both services. The snapshots reported zero retransmissions. On origin connections the median receive buffer was 769,765 bytes with Python and 1,064,777 bytes with Go's IPv4 listener. A Go implementation forced through the portable 32 KiB copy loop delivered 1,111 and 1,563 MiB/s on the shared and independent tunnels, respectively, against 1,485 and 1,840 MiB/s in the reference. [Socket snapshots and run measurements](results/egress-socket-options.json)

A second Linux candidate used one epoll loop to receive up to 256 KiB from each ready socket, then wrote in 64 KiB units on the next loop iteration. It applied high- and low-water thresholds to limit pending writes and recycled input buffers when a tunnel became idle. The same Linux TCP contract verified grant revocation, idle timeout and completion of a 1.75 MiB response after the client's write half closed.

| Transfer per arm and round | Throughput, Python → Go | p95, Python → Go | p99, Python → Go |
| --- | ---: | ---: | ---: |
| Four simultaneous HTTP/2 requests on one CONNECT | 1,483.97 → 986.51 MiB/s (−33.5%) | 2.163 → 3.372 ms | 2.716 → 4.032 ms |
| Four independent CONNECT tunnels | 1,945.34 → 1,241.93 MiB/s (−36.2%) | 3.634 → 4.222 ms | 4.229 → 5.978 ms |

Go completed new allowed CONNECTs at 3,216 requests/s against Python's 399 and used 12.6 MiB RSS after the independent transfer against Python's 81.7 MiB. Both throughput gates and three tail-latency gates failed. This comparison predates the switch to runner-owned socket grants. [All six rounds](results/egress-event-loop-comparison.json) · [Per-request measurements](results/egress-event-loop-samples.jsonl.gz) · [Candidate patch](testdata/event_loop.patch.gz)

A third Linux candidate gathered up to four 32 KiB buffers per nonblocking `recvmmsg` and sent each batch with `writev`. The real TCP tests passed for idle timeout, half-close and revocation of an active grant. Across three alternating pairs, throughput on one multiplexed HTTP/2 tunnel fell from 1,473.31 to 1,298.03 MiB/s (11.9%). Across four independent CONNECT/TLS sessions it fell from 1,922.35 to 1,553.29 MiB/s (19.2%). Both exceed the 10% regression limit. Reproduce in a separate checkout with `gzip -dc benchmarks/agent_model_relay/testdata/recvmmsg.patch.gz | git apply`, then build the relay and run the paired egress benchmark below. [Complete comparison](results/egress-recvmmsg-comparison.json) · [Request samples](results/egress-recvmmsg-samples.jsonl.gz)

## Egress comparison CPU placement

On the four-CPU Linux runners, the proxy has CPUs 2 and 3. The TLS origin and replay client run in the same isolated fixture container with CPUs 0 and 1. Use `--fixture-cpus 0,1 --isolate-peers --service-cpus 2,3` for both arms. The pinned fixture's `taskset` assigns CPU 0 to the origin and CPU 1 to the client before their Go runtimes start. Without this split, both Go processes can each schedule two processors on the same pair while the client measures end-to-end latency. The four concurrent requests, bytes per object, validation, alternating order and regression thresholds are identical.

To reproduce the shared-CPU measurements, omit `--isolate-peers` for **both** arms. Use a separate output directory for each placement. The summary rejects mixed CPU placements. Each set of measurements compares the two proxies on the same runner. Comparing absolute times across placements cannot establish a change in proxy speed.

## Reproduction

Use Docker on a Linux host or Docker Desktop, Go 1.26, Python 3.11+ and OpenSSL. Run from the repository root. The fixture and both service images should use the host's native architecture. The official reference image was AMD64-only at the time of this measurement, so both versions were built locally on ARM64. Build completion and warm-up are outside the measured interval.

```sh
scratch=$(mktemp -d)
git worktree add --detach "$scratch/reference" cfd5f149ea230b58c5611e14ed18e03e98bdb9b6
docker build -t logos-relay-python:reference -f "$scratch/reference/logos-agent/Dockerfile" "$scratch/reference"
docker build -t logos-relay-go:candidate -f logos-agent/model-relay/Dockerfile logos-agent/model-relay
bench=benchmarks/agent_model_relay
for pair in 'python 0' 'python 1' 'go 1' 'go 2' 'python 2' 'python 3' 'go 3'; do
  set -- $pair
  image=logos-relay-python:reference
  if [ "$1" = go ]; then image=logos-relay-go:candidate; fi
  python3 "$bench/measure.py" --service models --arm "$1" --image "$image" --round "$2" --out "$scratch/rounds" || exit 1
  python3 "$bench/measure.py" --service egress --arm "$1" --image "$image" --round "$2" --out "$scratch/rounds" \
    --service-cpus 4,5 --fixture-cpus 2,3 || exit 1
done
python3 "$bench/summarize.py" "$scratch/rounds" "$scratch/report"
```

For a machine with fewer than six logical CPUs, choose two disjoint native CPU sets. The stored initial Python baseline used the shorter workload and no affinity. The benchmark uses Docker permissions to create and remove uniquely named disposable containers and networks. Each run removes its fixtures on exit.

To reproduce the kernel-pipe experiment with the same transfer profiles, copy the candidate source into a disposable build directory. Use the resulting image for the Go egress arm in the paired commands above.

```sh
mkdir -p "$scratch/pipe-batch"
git archive 200295030ead61e9e556829d89e80839fac44e3e logos-agent/model-relay | tar -x -C "$scratch/pipe-batch" --strip-components=2
cp "$bench/testdata/pipe_batch_linux.go" "$scratch/pipe-batch/copy_linux.go"
docker build -t logos-egress-go:pipe-batch "$scratch/pipe-batch"
```

To reproduce the event-loop candidate, create a disposable checkout at `877a97c27`, apply the archived patch there with `gzip -dc /path/to/this/branch/benchmarks/agent_model_relay/testdata/event_loop.patch.gz | git apply`, then build `logos-agent/model-relay/Dockerfile` and run the same three egress pairs.

## Release comparison with runner-owned socket grants

The production worker isolates the Core credential on the runner. Both proxies send the session ID and token digest over the same Unix socket to a synthetic runner. The fixture returns only the authorized host policy. The Python release came from `619d1ed07`, the Go proxy from `406daec86`. Both ran on the same hosted Linux/amd64 machine with two disjoint CPU pairs. In three alternating pairs each process handled 480 denied and 480 fresh allowed CONNECTs and transferred 6 GiB of byte-verified objects. The workflow retains all round results and the two image identities. [Hosted run](https://github.com/LogosOSS/Logos/actions/runs/49024896424) · [Medians and individual runs](results/egress-socket-amd64.json) · [Raw samples](results/egress-socket-amd64.jsonl.gz)

| Workload | Python | Go | Change |
| --- | ---: | ---: | ---: |
| Denied CONNECTs/s | 4,285 | 12,470 | +191.0% |
| Fresh allowed CONNECTs/s | 1,330 | 6,365 | +378.4% |
| Shared HTTP/2 tunnel, MiB/s | 573.96 | 521.33 | −9.2% |
| Four independent tunnels, MiB/s | 728.99 | 696.57 | −4.4% |

Both sustained transfers were slower in Go. Both stayed within the 10% throughput threshold on this runner, and all four scenarios passed the p95 and p99 limits. The earlier arm64 results above measured the direct-to-Core grant implementation. To reproduce those historical comparisons using the current harness, add `--legacy-egress-grants` to each egress invocation. The current workflow checks out the matching socket-based baseline explicitly.

A second hosted run with the same proxy source reproduced both throughput passes. On four tunnels Python delivered 1,112.10 MiB/s and Go delivered 1,102.42 MiB/s. The four-tunnel p95 increased from 3.295 to 4.341 ms, exceeding both the relative and absolute limits. This run failed the latency gate. [Hosted run](https://github.com/LogosOSS/Logos/actions/runs/49025633970) · [Round results](results/egress-socket-amd64-repeat.json) · [Per-object timings](results/egress-socket-amd64-repeat.jsonl.gz)

Using buffered writes towards the origin and splice towards the client passed all gates on amd64. On arm64, four-tunnel p99 increased from 5.835 to 6.895 ms. [amd64 results](results/egress-asymmetric-amd64-comparison.json) · [arm64 results](results/egress-asymmetric-arm64-comparison.json)

Limiting the kernel's unsent queue to 128 KiB raised four-tunnel p99 from 6.401 to 7.412 ms on amd64 and from 5.145 to 6.853 ms on arm64. Four-tunnel throughput fell from 741.97 to 656.49 MiB/s on amd64 and changed from 788.14 to 789.70 MiB/s on arm64. Median fresh CONNECT throughput rose from 1,265 to 4,719/s on amd64 and from 1,178 to 3,466/s on arm64. [amd64 results](results/egress-lowat-amd64.json) · [arm64 results](results/egress-lowat-arm64.json)

The bounded read comparison passed all amd64 gates. On arm64, four-tunnel throughput was 830.22 → 826.88 MiB/s and p50 was 2.219 → 2.087 ms. The p99 increased from 5.303 to 6.378 ms, exceeding the latency limit. Fresh CONNECTs rose from 1,138 to 4,292/s on arm64 and from 1,322 to 5,489/s on amd64. [amd64 results](results/egress-records-amd64.json) · [arm64 results](results/egress-records-arm64.json)

The 128 KiB forwarding loop writes available bytes immediately and yields after a continuous bulk transfer reaches that size. Two hosted runs used identical proxy code and three alternating pairs each. Both amd64 runs passed all four scenarios. For four tunnels on arm64, p99 rose from **5.726 to 6.796 ms** in the first run and from **5.529 to 6.451 ms** in the second. The first exceeded the absolute 1 ms allowance by 0.070 ms. The second passed. Four-tunnel throughput changed from **740.46 to 801.09 MiB/s** and **835.32 to 832.62 MiB/s**, respectively. Every object passed the byte check in both runs. [First amd64](results/egress-fairshare-amd64.json) · [First arm64](results/egress-fairshare-arm64.json) · [Repeat amd64](results/egress-fairshare-repeat-amd64.json) · [Repeat arm64](results/egress-fairshare-repeat-arm64.json)

Two more Linux runs used the same 128 KiB scheduling interval. Both passed on amd64. On arm64, four-tunnel p99 was 4.801 → 4.848 ms in the third comparison and 5.382 → 6.720 ms in the fourth. The fourth exceeded its 6.382 ms limit despite higher throughput (797.04 → 814.54 MiB/s). Across four independent comparisons, two exceeded the arm64 tail limit. The subsequent Go implementation yields after every successful write of up to 64 KiB. [Third run](https://github.com/LogosOSS/Logos/actions/runs/49037805104) · [Fourth amd64](results/egress-fairshare-fourth-amd64.json) · [Fourth arm64](results/egress-fairshare-fourth-arm64.json)

Yielding after each write of up to 64 KiB passed all four scenarios on amd64 in two independent release comparisons. On arm64, both runs passed the denial, fresh CONNECT and shared-tunnel checks. With four independent tunnels the p99 exceeded the existing limit twice. Each run used three alternating Python/Go pairs on isolated CPU sets and verified every 512 KiB object against its expected bytes.

| Four independent tunnels on arm64 | Python p95 | Go p95 | Python p99 | Go p99 | p99 limit | Throughput, Python → Go |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| First comparison | 3.775 ms | 4.740 ms | 5.177 ms | 6.448 ms | 6.177 ms | 852.48 → 843.72 MiB/s |
| Independent repeat | 4.083 ms | 4.808 ms | 5.486 ms | 7.060 ms | 6.486 ms | 801.59 → 820.75 MiB/s |

Fresh allowed CONNECTs rose from 1,252 to 4,300/s and from 1,219 to 3,725/s in the two arm64 runs. The compressed samples contain 26,496 per-request timings per architecture and comparison. [First amd64](results/egress-per-write-amd64.json) · [First arm64](results/egress-per-write-arm64.json) · [Repeat amd64](results/egress-per-write-repeat-amd64.json) · [Repeat arm64](results/egress-per-write-repeat-arm64.json) · [First workflow run](https://github.com/LogosOSS/Logos/actions/runs/49043172809/attempts/1) · [Independent repeat](https://github.com/LogosOSS/Logos/actions/runs/49043172809/attempts/2)

The 256 KiB candidate flushes each read immediately and allows up to 256 KiB of sustained forwarding between scheduler yields. In eight local macOS/arm64 replays per interval, the median four-tunnel p99 was 1.433 ms with a yield after every write and 1.388 ms at 256 KiB. Their worst round p99s were 2.133 and 3.265 ms respectively. The local Go-only experiment uses no Python baseline. The paired Linux workflow supplies the release decision.

On native Linux, the 256 KiB interval passed all four scenarios twice on amd64. On arm64, both runs passed the admission, denial and single-tunnel checks. Four independent tunnels met the p99 limit once and exceeded it in the second comparison, despite higher throughput in both.

| Four independent tunnels on arm64 | Python p95 | Go p95 | Python p99 | Go p99 | p99 limit | Throughput, Python → Go |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| First comparison | 4.126 ms | 4.866 ms | 5.504 ms | 6.432 ms | 6.504 ms | 800.23 → 816.19 MiB/s |
| Independent repeat | 3.873 ms | 4.792 ms | 5.071 ms | 6.943 ms | 6.071 ms | 816.00 → 831.59 MiB/s |

Both runs used `b415b3020` and the same released Python source. Fresh allowed CONNECTs rose from 1,170 to 3,610/s and from 1,208 to 3,901/s on arm64. Three pairs on each architecture checked every object. [First amd64](results/egress-256k-amd64.json) · [First arm64](results/egress-256k-arm64.json) · [Repeat amd64](results/egress-256k-repeat-amd64.json) · [Repeat arm64](results/egress-256k-repeat-arm64.json) · [First workflow run](https://github.com/LogosOSS/Logos/actions/runs/49045082887/attempts/1) · [Independent repeat](https://github.com/LogosOSS/Logos/actions/runs/49045082887/attempts/2)
