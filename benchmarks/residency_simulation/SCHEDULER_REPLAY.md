# Measuring scheduler and forecast changes separately

The baseline is `78cb38ef16ff8511774a9512931a911b0d41dc5a`. The only
application change under test is in `worker/wait_estimate.go`. The archived
Python scheduler experiment and its limitations are described in the
[historical validation](PAPER_REPLAY.md).

## Design

1. **Hardware evidence.** The v3 artifact has real engine readbacks and
   time series. For each active sample, match model, process, node, launch
   time, tensor parallelism, KV budget and context. Divide measured KV tokens
   by the full context and round down to reconstruct the concurrency hint.
   The timeline does not directly export `num_parallel`. Demand had 69,178
   of 156,277 active lane samples above the hint. Of those, 68,241 (98.65%)
   had no engine waiters. For Simple the corresponding counts are 79,334 of
   150,450 and 74,176 (93.50%). Long decodes contribute many samples.
   This validates the distinction between running and queued work. The
   orchestrator queue is separate.
2. **Free scheduling.** Use the actual Go `Registry`, `RecordDemand`,
   readiness calculation, streaming `AcquireQueued`, peer selection, leases,
   status processing, drains, residency loops and in-memory WebSocket commands
   under Go's virtual clock. Both policies see identical offered arrivals,
   per-task lengths and initial placements. No benchmark permits bypass
   admission. Both runs use 60 s idle sleep and the paper's one-hour deadline.
   The simple policy can emit estimates but does not use them to rank peers.
3. **Paired prediction.** On each candidate Demand decision, calculate the
   baseline warm queue term from the same locked state before admission.
   Keep the other terms identical. Only the candidate affects routing.
   Use the original prediction even on a reroute. Compare to the first
   simulated content token from the same virtual instant, including queueing.
   A later stream failure retains this measurement. A missing prediction or
   token never becomes a zero error. Error is forecast minus elapsed seconds.
   The comparison also checks the shadow formula against the unchanged build.
4. **Inputs.** The control uses the independent NoSleep lengths for seeds
   42–44 and each seed's pre-traffic Simple placement for both policies. Check
   all schedules against the frozen historical replay. The validation uses
   new shuffles and joint length draws for seeds 45–50 from the seed 42
   control distribution. Cycle through the same three placements. A stress
   run with seeds 51–56 serializes concurrent prefills on each lane, including
   the cost of reservations retained on interruption. Normal runs use the
   historical concurrent prefill assumption. Every profile includes 1,500
   requests. Repetitions sample asynchronous scheduling and random tie breaks.
   They do not add independent workloads.

The simulated workers use the paper service model, KV pressure and preemption,
a 100 ms coalesced status interval after changes, per-lane sequence ceilings
of 99 (two GPUs) or 200 (single GPU), and a 1 s sleep/delete cost. The harness
models an already authorized named stream. It passes exact prompt counts plus
the standard window reserve for admission. Real prompt estimation, HTTP,
tokenization, database and network overhead are omitted. Learning starts empty
and uses the registry's 0.2 update weight on prior observations. The worker
prefill estimate subtracts one decode step, which the registry adds separately.
Completed streams supply individual measurements in place of telemetry
histogram intervals. This and deterministic prefill rates make sub-second
precision optimistic. The service model never consults a scheduler prediction.
The historical planner and Go registry have different admission and feedback
paths. Only the Go builds isolate the estimator change.

## Reproduce

From the repository root, set `PACKAGE` as in [Paper replay](PAPER_REPLAY.md).
Use the PR checkout, Python 3.13.18 and Go 1.26.11 with the project's pinned
modules. The baseline uses a Go overlay with the original estimator, leaving
the test harness identical. Check that the only changed non-test Go source in
the orchestrator since the base is the estimator. Run each comparison in
fresh output directories. No live services are required.

```bash
set -euo pipefail
export PYTHONHASHSEED=0 GOMAXPROCS=1
base=78cb38ef16ff8511774a9512931a911b0d41dc5a
out="$PWD/benchmarks/residency_simulation/reports/comparison"
mkdir -p "$out"
git diff --name-only "$base" HEAD -- 'logos-orchestrator/go/*.go' ':!*_test.go'
file=logos-orchestrator/go/worker/wait_estimate.go
git show "$base:$file" > "$out/old.go"
python3 - "$file" "$out" <<'PY'
import json, pathlib, sys
source, out = map(pathlib.Path, sys.argv[1:])
(out / 'overlay.json').write_text(json.dumps({'Replace': {str(source.resolve()): str(out / 'old.go')}}))
PY
(
  cd logos-orchestrator/go
  go test -c -overlay="$out/overlay.json" -o "$out/base.test" ./worker
  go test -c -o "$out/new.test" ./worker
)
python3 -m benchmarks.residency_simulation.paper_concurrency --package "$PACKAGE" > "$out/hardware.json"
python3 -m benchmarks.residency_simulation.paper_replay --package "$PACKAGE" --out "$out" --mode control-simple

replay_series() {
  local name=$1 reps=$2 version i dir input
  shift 2
  for version in base new; do
    for ((i=1; i<=reps; i++)); do
      dir="$out/$name-$version-$i"
      python3 -m benchmarks.residency_simulation.current_replay --package "$PACKAGE" --out "$dir" --prepare "$@"
      for input in "$dir"/*.in.json; do
        LOGOS_REPLAY_PATH="${input%.in.json}" "$out/$version.test" -test.run='^TestPaperReplay$' -test.v
      done
      python3 -m benchmarks.residency_simulation.current_replay --package "$PACKAGE" --out "$dir" --summarize "$@"
    done
  done
  python3 -m benchmarks.residency_simulation.compare_replay \
    --baseline "$out/$name-base-"* --candidate "$out/$name-new-"* > "$out/$name.json"
}
replay_series paper 4 --historical "$out/control-simple.json"
replay_series hold 2 --workload observed --seed 45 --seed 46 --seed 47 --seed 48 --seed 49 --seed 50
replay_series serial 1 --workload observed --serial-prefill --seed 51 --seed 52 --seed 53 --seed 54 --seed 55 --seed 56
```

Per-run JSON and CSV files include hashes, per-profile and pooled statistics,
per-tier errors, requests above 10 s, reroutes, timeouts and forecast coverage.
The same input does not imply a deterministic sequence of scheduler decisions.

## Results from the paired experiment

### Scheduling outcomes

Entries are medians of the per-seed, per-repetition measurements. Each pools
the four patterns, giving 6,000 requests. TTFT percentiles are seconds for
completed streams. The 10 s metric counts complete streams with TTFT at most
10 s over all submissions. RPS includes draining. Failures and timeouts are
counts across all repetitions (72,000 submissions per row in each of the
first two groups and 36,000 per row for serialized prefill). Context
exhaustion counts as a failure. The timeout column is a subset of failures.

| Workload | Version | Policy | p50 | p95 | p99 | Within 10 s | RPS | Failures | Timeouts |
|---|---|---|---:|---:|---:|---:|---:|---:|---:|
| Control | Base | Simple | 0.462 | 181.1 | 1718.3 | 77.90% | 0.251 | 600 | 216 |
| Control | Base | Demand | 0.457 | 518.9 | 1869.6 | 78.59% | 0.254 | 384 | 0 |
| Control | New | Simple | 0.463 | 606.1 | 2192.8 | 76.58% | 0.251 | 588 | 204 |
| Control | New | Demand | 0.455 | 420.1 | 2270.2 | 79.00% | 0.253 | 384 | 0 |
| Validation | Base | Simple | 0.496 | 51.8 | 149.0 | 81.26% | 0.281 | 256 | 0 |
| Validation | Base | Demand | 0.489 | 63.1 | 211.4 | 82.50% | 0.281 | 256 | 0 |
| Validation | New | Simple | 0.494 | 49.2 | 124.6 | 81.08% | 0.281 | 256 | 0 |
| Validation | New | Demand | 0.481 | 59.6 | 163.9 | 82.42% | 0.281 | 256 | 0 |
| Serialized | Base | Simple | 0.584 | 53.2 | 166.8 | 78.91% | 0.262 | 148 | 0 |
| Serialized | Base | Demand | 0.554 | 58.7 | 138.2 | 80.47% | 0.262 | 148 | 0 |
| Serialized | New | Simple | 0.583 | 60.3 | 176.6 | 78.73% | 0.262 | 148 | 0 |
| Serialized | New | Demand | 0.560 | 63.3 | 166.5 | 80.07% | 0.262 | 148 | 0 |

For comparison, the historical planner simulation using the same control
inputs and common Simple placements had 62.90% within 10 s for Demand and
78.37% for Simple. Demand's p50/p95/p99 were 0.510/1194/2528 s and Simple's
were 0.495/845/2457 s. On actual paper hardware the 10 s shares were 60.87%
and 72.77%. Demand outperformed Simple on throughput in every measured seed.
The historical replay reverses that throughput ordering. The transition to
the Go baseline suggests a substantial Demand improvement on the 10 s
metric under this workload, with limited support for hardware extrapolation.

### Accuracy on the same decisions

The table pools signed and absolute forecast errors in seconds from the
candidate's Demand runs. Each pair uses the same snapshot, request and outcome.
Coverage was 71,998/72,000 on control, 71,991/72,000 on validation and
35,999/36,000 on serialized prefill. Both estimates were missing for the
remaining 12 requests. Reroutes (8,071, 7,114 and 3,611 respectively) are
included. Excluding them, validation MAE fell from 20.32 to 8.12 s.

| Workload | Formula | Mean signed | Median absolute | Mean absolute | p95 absolute |
|---|---|---:|---:|---:|---:|
| Control | Base | −36.31 | 1.802 | 78.58 | 348.39 |
| Control | New | −50.73 | 0.004 | 64.47 | 262.42 |
| Validation | Base | +7.34 | 0.311 | 21.09 | 96.45 |
| Validation | New | −3.79 | 0.005 | 10.02 | 49.35 |
| Serialized | Base | +5.24 | 1.997 | 29.92 | 106.42 |
| Serialized | New | −8.27 | 0.178 | 16.62 | 59.14 |

On validation, warm MAE fell from 18.18 to 0.44 s. For TTFT above 10 s
the corresponding MAE barely moved (47.02 to 46.81 s). Removing a warm
overestimate exposes the separate underestimation of long waits during
reclamation. On the control workload the mean signed error becomes more
negative. Cold loads, wake and victim-drain estimates remain unchanged.

**Interpretation.** The change improves warm forecasts. Scheduling effects
are mixed. The p99 regression on control and serialized prefill, the large
variation even between unchanged Simple runs, and the lack of a sustained
throughput gain warrant a hardware comparison before switching policies.
