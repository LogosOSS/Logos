# Worker feedback and first content

The Go worker reports how many requests it holds when streams start or end.
It samples vLLM and device state separately. The distinction matters when
an engine still reports an active decode after the last lease was released.
That observation can delay sleep and the next model activation.

## Reproduce the timing experiment

Use the [paper workload and prerequisites](SCHEDULER_REPLAY.md). From
the repository root, with `PACKAGE` pointing to the extracted v3 package,
run the same observed workload and initial placement for both policies.

```sh
out=$(mktemp -d)
(cd logos-orchestrator/go && go test -c ./worker -o "$out/worker.test")
python3 -m benchmarks.residency_simulation.current_replay --package "$PACKAGE" \
  --out "$out" --workload observed --seed 930 --worker-feedback --prepare
for file in "$out"/*.in.json; do
  GOMAXPROCS=1 LOGOS_REPLAY_PATH="${file%.in.json}" "$out/worker.test" -test.run '^TestPaperReplay$'
done
python3 -m benchmarks.residency_simulation.current_replay --package "$PACKAGE" \
  --out "$out" --workload observed --seed 930 --worker-feedback --summarize
```

In one run of this example, both arms completed 5,984 of 6,000 requests.
Demand achieved 83.68% within 10 s and 39 / 97 s p95 / p99. Simple
achieved 79.85% and 88 / 256 s. The median favored Simple, 444 vs
462 ms. The virtual clock fixes offered work, but concurrent scheduling
can change the order of otherwise simultaneous events. Use several
seeds and repetitions before drawing conclusions about the tails.

* The default historical replay coalesces changes over 100 ms and
  refreshes all metrics at once, with a 60 s idle timer. It remains
  available for older comparisons.
* `--worker-feedback` uses occupancy messages, a 15 s telemetry interval,
  full reports on lifecycle changes and a 1,800 s idle timer. The client
  verifies that the binary reported this mode. This changes several
  assumptions together. The 15 s interval applies to status samples.
  The estimator still learns on completion of each request. The replay
  cannot measure transport speedup.
* The delays in `replay_feedback_test.go` are midpoints of 24 intervals
  between the last unchanged and first changed status revision on an
  isolated development GPU. The median interval bounds were 4.63 and
  8.30 ms relative to processing start. Polls observed an unchanged
  engine sample timestamp. The same draw is used for completion as a
  modeling assumption. This measures feedback visibility on one node
  and does not isolate wire latency.
* For service sensitivity, a prepared JSON request can supply
  `"potential":[0.05,0.07,0.09,0.12]` in seconds. These illustrative
  values correspond to idle, one decode, multiple decodes and at least
  one admitted request still awaiting its first token. The engine selects a value at initial admission after any
  queueing. It reports `service_actual` and `group` (absent for group
  zero). The scheduler never receives these draws. The example command
  above uses the ordinary token-based engine without this optional input.
  For hand-edited inputs, capture the binary output with `-test.v` in
  `"${file%.in.json}.log"` and run
  `python3 -m benchmarks.residency_simulation.scheduler_summary --variant "D=demand:$out" --variant "S=simple:$out"`.
  This checks the engine draws and feedback mode. The normal
  `current_replay --summarize` verifies the original input hashes and
  rejects edits.

## Measure transport separately

See the [worker benchmark commands](../../logos-workernode/README.md#occupancy-updates).
With five synthetic lanes, four local runs on arm64 measured a median
203 µs per complete report in the registry. One full report per three
messages took 122 µs per message, one per 32 took 17 µs. This includes
decoding and scheduling state updates.

A separate loopback comparison used the Go lane engine, worker session,
orchestrator registry and a synthetic HTTP stream. Eight alternating
blocks of 64 requests per arm and scenario measured the first nonempty
content delta from `Registry.Stream`. The two builds completed all
12,288 requests. There was no GPU, SQL or public gateway in this comparison.

| Five lanes, 30 ms synthetic service | Full reports p50 / p95 / p99 (ms) | Negotiated counts p50 / p95 / p99 (ms) | Completed/s before → after |
|---|---:|---:|---:|
| 1 stream | 32.29 / 32.86 / 33.13 | 32.39 / 32.71 / 33.75 | 31.23 → 31.15 |
| 8 streams | 32.31 / 33.53 / 33.94 | 32.33 / 33.21 / 33.55 | 247.11 → 247.45 |
| 32 streams | 34.07 / 36.30 / 37.22 | 33.06 / 34.64 / 34.94 | 911.70 → 948.23 |

With 32 streams, p95 and throughput improved in seven of eight blocks.
The sequential case shows the limits of the change. It reduces overhead
under contention and cannot remove GPU service time or a model switch.
