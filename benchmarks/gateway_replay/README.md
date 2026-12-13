# Inference gateway replay

The replay runs the publicly routed inference APIs against either the Java gateway on main at `2bb398709ed1eab434132c05d2d784aa03c03e9a` or the standalone Go service. Each gets two CPU cores and 2 GiB RAM under Linux. Both use the same PostgreSQL instance on a Docker volume with synchronous commits, Valkey, prices, deterministic request schedule and synthetic upstream. The runner stops the other gateway and verifies its port is closed in every round.

## Workload

The production profile covers 23–29 November 2026 UTC. It contains 144,489 logged requests after excluding provider benchmarks. Of those, 43,754 used direct cloud billing. The selected one-minute window has 166 direct cloud and 24 other arrivals. The generator replays this window using synthetic text, rounded service times, token counts, per-second arrivals and a deterministically assigned endpoint mix. The other 24 requests go through an HTTP stand-in for local orchestration. Production request content and identifiers are unnecessary. [Weekly aggregates](results/production-profile.json) · [Replay input](results/windows.json)

* The **peak** run reproduces the arrival clock and service delays. The streaming share is set to 20% before assigning operations. Embeddings use ordinary JSON.
* The **stress** run sends eight copies of the window on an eight-times-compressed clock with minimal provider delay and a 50% streaming setting. Each gateway receives 1,520 requests per repetition.
* The gateway uses an application key with both shared rate limits, a monthly budget, 39 allowed deployments and 170,000 prior ledger rows. Another key has 25,000 rows. The fixture includes 37 teams, 170 keys, 130 models, 190 deployments and 340 price rows. The production tables were larger.
* Each fresh gateway first serves an additional 1,520 warm-up requests. The reported results exclude those requests. Both arms exercise durable writes. Status, content, token usage and prices are checked for every response. The verifier independently compares all new cloud ledger rows and their token usage against the expected multiset.

## Interpreting timings

**End-to-end** runs from sending the request to consuming its complete HTTP response. **Outside the provider** is computed for each request by subtracting the service time measured by the synthetic upstream before aggregating percentiles. It includes client, transport, gateway and storage time. **Arrival to forwarding** is a separate database measurement between the gateway's two timestamps. In production Java's p95 for that phase was 346.888 ms. Both implementations perform it in a few milliseconds on the isolated fixture. The replay cannot establish what caused the longer production tail.

PostgreSQL clock phases, client time to first content and the complete response are reported separately for each round. CPU seconds per 1,000 requests include the gateway, PostgreSQL and Valkey cgroups. RSS covers the gateway process. The JVM also hosts the management application during its run. The Go process has a dedicated inference role. The timed workload does not load the optional MiniLM semantic cache weights. Production continues to run the separate management service. This experiment measures neither WAN TLS nor real provider inference, geographic latency or GPU contention. The tested mix covers Chat Completions, Responses and Embeddings. The functional suite covers additional operations.

## Decision benchmark

The Go service at `c311db30` and the Java control were compared using the two executables recorded in [the HTTP contract](results/integrated-contract.json). This run used a freshly migrated database with 195,000 seeded history rows. Local builds, tests and the contract replay had finished before the timing rounds started. The order was Java/Go, Go/Java, then Java/Go. Both services received a fresh process and a 1,520-request warm-up for each round.

| Three paired rounds | Java | Go |
|---|---:|---:|
| Peak end-to-end p50 | 523.17 ms | 516.29 ms |
| Peak end-to-end p95 | 6,323.90 ms | 6,318.53 ms |
| Peak p95 outside the provider | 26.39 ms | 16.44 ms |
| Stress end-to-end p95 | 8.79 ms | 6.75 ms |
| Stress end-to-end p99 | 16.83 ms | 19.44 ms |
| Stress CPU seconds per 1,000 requests | 6.17 | 3.03 |
| Stress gateway RSS, median snapshot | 525.08 MiB | 17.33 MiB |

On the peak replay 520 of 570 matched requests finished earlier in Go. The median paired saving was 6.29 ms. Across the three burst rounds, individual p95s were 10.38, 8.59, 8.45 ms for Java and 5.52, 6.69, 8.88 ms for Go. Each arm returned the expected responses for 5,130 measured requests and produced exactly 4,482 matching cloud ledger rows. The other 648 went to the local-service stand-in. [Per-round metrics](results/comparison.json) · [Every measured response](results/samples.jsonl.gz) · [Ledger verification and phase timings](results/verification.jsonl)

## Earlier integrated build

The integrated Linux ARM64 executable had SHA-256 `e6e0db5850eee4a65aba04632910db8a6832cb9d9f1f89bd2a7b2df4f5dd4711`. Each arm served 570 peak requests and 4,560 stress requests across three paired rounds. All 4,482 expected cloud ledger entries per arm matched. The first integrated warm-up started after ledger ID 218,406. The database retained earlier synthetic runs, so both arms also saw more traffic history with each round.

| Metric | Java | Go |
|---|---:|---:|
| Peak end-to-end p50 | 521.63 ms | 515.11 ms |
| Peak end-to-end p95 | 6,324.26 ms | 6,313.74 ms |
| Peak p95 outside the provider | 28.74 ms | 16.34 ms |
| Stress p95 end-to-end, median of the three round p95s | 10.63 ms | 5.55 ms |
| Stress CPU seconds per 1,000 requests | 7.13 | 2.75 |
| Stress gateway process RSS, median of three snapshots | 481.93 MiB | 16.49 MiB |

The median *paired* peak request finished 6.40 ms earlier on Go. The complete peak replay spent most of its time in the upstream. Java stress round 2 was an outlier. Its p95 was 199.95 ms, compared with 10.63 and 9.19 ms in rounds 1 and 3. Go's corresponding p95s were 4.92, 5.55 and 6.06 ms. The pooled stress p95s were 70.71 ms and 5.54 ms. Round 3's p99 favored Java at 13.19 ms versus 14.29 ms. The recommendation to move to Go for this workload rests on the paired peak savings and the consistent direction of the stress p95 and CPU results. [Per-round metrics](results/integrated-comparison.json) · [Verified request samples](results/integrated-samples.jsonl.gz) · [Billing checks and database phase timings](results/integrated-verification.jsonl)

## Reproduction

Use a Docker host with enough capacity for the gateway, database, Valkey, workload generator and upstream. Install Git, Go 1.26.11, Java 25, Maven, Python 3 and the PostgreSQL command-line client. From the repository root, export paths to the binaries and the Java reference. The following commands use a new scratch directory.

```sh
scratch=$(mktemp -d)
export GATEWAY_REPLAY_BIN="$scratch/bin"
mkdir -p "$GATEWAY_REPLAY_BIN"
git worktree add --detach "$scratch/reference" 67d04e0c36af6e5fc89df408af221c418c25d948
mvn -q -f "$scratch/reference/logos-webservice/pom.xml" -DskipTests package
export GATEWAY_REPLAY_WAR="$scratch/reference/logos-webservice/target/logos-webservice-0.0.1-SNAPSHOT.war"
export GATEWAY_REPLAY_JRE=eclipse-temurin:25-jre

# Use amd64 instead of arm64 on an x86-64 Docker host.
export GOOS=linux GOARCH=arm64 CGO_ENABLED=0
go -C logos-gateway build -trimpath -o "$GATEWAY_REPLAY_BIN/gateway" .
go -C benchmarks/gateway_replay build -trimpath -o "$GATEWAY_REPLAY_BIN/replay" ./cmd/replay
go -C benchmarks/gateway_replay build -trimpath -o "$GATEWAY_REPLAY_BIN/upstream" ./cmd/upstream

cd benchmarks/gateway_replay
python3 contract.py run --out "$scratch/contract.json"

# Reproduce the published performance comparison with its original Java build.
git -C "$scratch/reference" switch --detach 2bb398709ed1eab434132c05d2d784aa03c03e9a
mvn -q -f "$scratch/reference/logos-webservice/pom.xml" -DskipTests clean package
python3 measure.py setup
for pair in 'java 1' 'go 1' 'go 2' 'java 2' 'java 3' 'go 3'; do
  set -- $pair
  python3 measure.py run --variant "$1" --round "$2" --out "$scratch/samples"
done
python3 summarize.py "$scratch/samples" > "$scratch/comparison.json"
docker compose -f compose.yaml down --volumes
```

The contract suite was also repeated after the review changes. It checks the public HTTP and ledger results plus local GPU scheduling and cloud isolation. [Post-review contract and artifact hashes](results/reviewed-contract.json)

The quantitative project is named `logos-gateway-replay` and uses localhost port 35440. The contract test creates and removes a separate project. Its Go-only cases explicitly verify that the configured orchestrator port refuses connections. The Java comparison uses a reference WAR built before the public gateway moved out of the management service. Its SHA-256 and the measured Go executable's SHA-256 are recorded in the contract output.

Each of the three six-run series has separate result files. Each raw sample carries the implementation, scenario, round and deterministic request ID. The percentile calculation uses nearest rank. Pairwise differences compare the same request in the same repetition. [Initial comparison](results/initial-comparison.json) · [Initial samples](results/initial-samples.jsonl.gz) · [Integrated HTTP and billing contracts](results/integrated-contract.json)
