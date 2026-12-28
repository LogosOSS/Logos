# Measuring scheduler and forecast changes separately

The baseline is `78cb38ef16ff8511774a9512931a911b0d41dc5a` (Base).
`dac42eed5586885ae372f642abc564bb2b43f30a` corrects warm concurrency
(Warm). Build `2035a47a7fd26716c6c076d9439ffe88b95fec75` also estimates
stalls on necessary eviction victims (Both). The [subsequent scheduler
experiment](PLACEMENT_REPLAY.md) uses Both as its reference.
The policies are always explicit. Changing the repository default
has no effect on the comparison. See the [historical validation](PAPER_REPLAY.md)
for the archived Python scheduler experiment and its limitations.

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
3. **Paired prediction.** At each candidate Demand decision, calculate all
   three formulas for every eligible worker on the same locked state before
   admission. Only the candidate affects routing. Reconstruct the original
   warm term and the drain cost before the stall adjustment. Verify the two
   reference formulas against their respective builds. Measure from this
   decision instant until the first simulated content token, including all
   queueing. Keep measurements even if a stream fails after that token.
   Missing forecasts and missing tokens never count as zero error.
4. **Reroutes.** The primary comparison uses the worker predicted at decision
   time even if a different one later serves the request. As a sensitivity
   check, retrieve all three saved forecasts for the eventual serving worker.
   This retrospective grouping uses no later telemetry and cannot steer the
   queue. Missing estimates remain missing. Reports also include a group
   restricted to unchanged routes.
5. **Inputs.** Each policy starts from the same pre-traffic Simple placement.
   Verify the four control schedules against the frozen historical replay
   (NoSleep lengths, seeds 42–44). Use seeds 57–62 for new joint draws and
   task shuffles from the seed 42 control library. Seeds 63–68 additionally
   serialize prefill on each lane. Seeds 69–74 use the historical long-decode
   sensitivity model, imputing context exhaustion at the measured rate of
   censored long responses. Rotate through the same three starting placements.
   After checking seed variation we ran two more sets with the unchanged
   formula and normal prefill (Check A, 75–80 and Check B, 81–86).
   Seeds 57–86 were held out of estimator development. They share calibration
   data. Repetitions sample asynchronous scheduling and random tie breaks.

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
paths. Workers expose E2E histograms, so the simulated lane status omits
a separate rolling median. The busy-drain budget is 600 s as in the standard
Compose template. The 3,600 s client deadline is independent of that budget.

## Why adjust the estimate?

On development workloads, most delays above 10 s involved reclaim before
waking a sleeping model. A lease can outlive many typical service intervals.
Using only its elapsed time overpredicted the remaining work, particularly
when another lane could become available first. A floor based solely on the
oldest target waiter also increased error on resampled traffic. Adding a full
stall to the queue counted overlapping waits twice.

The selected rule uses the oldest outstanding reservation on each necessary
victim. Limit its age by the time left in a full context at the observed
decode rate, and by how long this target already had an eligible waiter.
Use the maximum across victims as a floor on the combined queue and reclaim
estimate. No knowledge of the actual output length is needed. The rule has
no effect on a first arrival with no pending waiter, on unobserved leases,
or without a usable decode rate and context. See the [estimator details](../../logos-orchestrator/docs/ettft-scheduling.md).

## Reproduce

From the repository root, set `PACKAGE` as in [Paper replay](PAPER_REPLAY.md).
Use the PR checkout with its Git history, Python 3.13.18 and Go 1.26.11 with
the project's pinned modules. Run in a clean shell without scheduler overrides.
Use a fresh output directory. No live services are required.

The Go overlays restore the application files for each reference
build. They omit unit tests for APIs absent from those builds. The
replay harness and simulated worker are identical. Each run sets the policy
explicitly, independent of the deployment defaults.

```bash
set -euo pipefail
export PYTHONHASHSEED=0 GOMAXPROCS=1
out="$PWD/benchmarks/residency_simulation/reports/comparison"
mkdir -p "$out"
python3 - "$out" <<'PY'
import json
import pathlib
import subprocess
import sys

out = pathlib.Path(sys.argv[1])
root = pathlib.Path('logos-orchestrator/go/worker')
versions = {
    'base': '78cb38ef16ff8511774a9512931a911b0d41dc5a',
    'first': 'dac42eed5586885ae372f642abc564bb2b43f30a',
    'final': '2035a47a7fd26716c6c076d9439ffe88b95fec75',
}
for name, rev in versions.items():
    overlay = {}
    for file in ('eviction.go', 'wait_estimate.go', 'residency.go', 'warm.go',
                 'reclaim.go', 'registry.go', 'queue_placement.go', 'cold.go', 'replication.go',
                 'drain_ws_probe_test.go', 'queue_placement_test.go', 'eviction_test.go'):
        source = root / file
        target = out / (name + '-' + file)
        target.write_bytes(subprocess.check_output(['git', 'show', rev + ':' + str(source)]))
        overlay[str(source.resolve())] = str(target.resolve())
    for file in ('drain_stall_test.go', 'warm_histogram_test.go', 'placement_progress_test.go',
                 'placement_sequence_test.go', 'fresh_status_test.go', 'wide_demand_test.go'):
        if (root / file).exists():
            overlay[str((root / file).resolve())] = ''
    (out / (name + '.json')).write_text(json.dumps({'Replace': overlay}))
PY
(
  cd logos-orchestrator/go
  for build in base first final; do
    go test -c -overlay="$out/$build.json" -o "$out/$build.test" ./worker
  done
)
python3 -m benchmarks.residency_simulation.paper_concurrency --package "$PACKAGE" > "$out/hardware.json"
python3 -m benchmarks.residency_simulation.paper_replay --package "$PACKAGE" --out "$out" --mode control-simple

replay_series() {
  local name=$1 reps=$2 version i dir input
  shift 2
  for version in base first final; do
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
    --baseline "$out/$name-base-"* --first "$out/$name-first-"* \
    --candidate "$out/$name-final-"* > "$out/$name-3.json"
}
replay_series matched 4 --historical "$out/control-simple.json"
replay_series sample 2 --workload observed --seed 57 --seed 58 --seed 59 --seed 60 --seed 61 --seed 62
replay_series single 1 --workload observed --serial-prefill --seed 63 --seed 64 --seed 65 --seed 66 --seed 67 --seed 68
replay_series stress 2 --workload long --seed 69 --seed 70 --seed 71 --seed 72 --seed 73 --seed 74
replay_series more 1 --workload observed --seed 75 --seed 76 --seed 77 --seed 78 --seed 79 --seed 80
replay_series more2 1 --workload observed --seed 81 --seed 82 --seed 83 --seed 84 --seed 85 --seed 86
python3 - "$out" <<'PY'
import json
from pathlib import Path
import sys
from benchmarks.residency_simulation.compare_replay import _route_errors

root = Path(sys.argv[1])
rows = []
for series in ('sample', 'single', 'stress', 'more', 'more2'):
    for path in sorted(root.glob(series + '-final-*/*-demand.out.json')):
        for pattern in json.loads(path.read_bytes()):
            rows.extend(pattern)
(root / 'held-out.json').write_text(json.dumps(_route_errors(rows, True), indent=2))
PY
```

Per-run JSON and CSV files include hashes, per-profile and pooled statistics,
per-tier errors, requests above 10 s, reroutes, timeouts and forecast coverage.
SHA-256 checks ensure the schedule, lengths and initial placements agree across
policies, builds and repetitions. Scheduling remains nondeterministic.


## Results

The six series contain 1,944,000 simulated submissions across three builds
and two policies. Each run pools 1,500 requests per traffic pattern, for
6,000 requests across burst, Poisson, sequential and mixed traffic.

### Accuracy on candidate Demand decisions

Error is forecast minus elapsed seconds. Negative bias means underestimation.
Pool individual observations, including reroutes. The slow subset is defined
by measured TTFT above 10 s. The last column uses the serving worker snapshot.

Across the five held-out series, the three estimates were available for
251,972 of 252,000 Demand requests. Of 47,271 measured waits above 10 s,
44,170 involved waking a model after reclaim. Only 134 involved a cold start.
The additional correction changed 5,626 forecasts. The pooled result weights
each observation equally and intentionally includes the Long stress series.

| Formula | Bias | Median absolute | MAE | p95 absolute | MAE above 10 s | p95 absolute above 10 s | MAE on serving worker |
|---|---:|---:|---:|---:|---:|---:|---:|
| Base | −9.66 | 1.407 | 42.20 | 144.51 | 153.85 | 957.80 | 45.08 |
| Warm | −21.96 | 0.008 | 30.02 | 80.74 | 150.93 | 949.50 | 31.70 |
| Both | −19.18 | 0.008 | 28.06 | 79.32 | 140.38 | 887.73 | 30.19 |

The large change in median absolute error depends on the idealized worker.
Restricting the pool to the three resampled groups without extra stress
(Validation, Check A, Check B) gives MAE of 26.74 / 16.17 / 15.60 s.

| Workload | Formula | Bias | Median absolute | MAE | p95 absolute | MAE above 10 s | p95 absolute above 10 s | MAE on serving worker |
|---|---|---:|---:|---:|---:|---:|---:|---:|
| Control | Base | -42.02 | 1.728 | 81.12 | 413.40 | 326.29 | 1819.98 | 86.16 |
| Control | Warm | -55.45 | 0.004 | 67.97 | 331.42 | 325.39 | 1819.98 | 71.49 |
| Control | Both | -50.19 | 0.004 | 64.06 | 284.22 | 306.13 | 1619.00 | 64.64 |
| Validation | Base | 4.06 | 0.377 | 20.08 | 87.18 | 54.41 | 181.24 | 21.69 |
| Validation | Warm | -5.21 | 0.005 | 10.87 | 47.18 | 54.40 | 180.37 | 11.46 |
| Validation | Both | -4.47 | 0.005 | 10.38 | 46.85 | 51.46 | 166.82 | 11.65 |
| Serialized | Base | 1.23 | 1.986 | 41.67 | 136.98 | 132.69 | 834.24 | 45.18 |
| Serialized | Warm | -16.58 | 0.198 | 24.14 | 60.83 | 116.35 | 772.90 | 26.23 |
| Serialized | Both | -14.79 | 0.199 | 22.61 | 61.11 | 108.47 | 654.53 | 25.42 |
| Long | Base | -35.68 | 1.999 | 73.39 | 418.38 | 283.01 | 1427.64 | 76.82 |
| Long | Warm | -48.55 | 0.005 | 60.65 | 319.77 | 281.77 | 1427.41 | 63.10 |
| Long | Both | -42.41 | 0.005 | 55.69 | 256.57 | 257.89 | 1292.71 | 58.81 |
| Check A | Base | 7.50 | 0.899 | 18.41 | 88.48 | 36.07 | 126.48 | 20.37 |
| Check A | Warm | -3.27 | 0.005 | 7.68 | 42.20 | 35.92 | 125.60 | 8.22 |
| Check A | Both | -3.16 | 0.005 | 7.71 | 42.19 | 35.97 | 126.46 | 8.21 |
| Check B | Base | -13.07 | 1.520 | 48.40 | 197.86 | 171.67 | 978.98 | 52.74 |
| Check B | Warm | -26.35 | 0.005 | 35.28 | 117.86 | 171.16 | 978.60 | 38.11 |
| Check B | Both | -22.56 | 0.005 | 33.94 | 119.34 | 164.16 | 969.02 | 36.53 |

| Workload | Sent | Content tokens observed | Forecast pairs | Reroutes | Paired above 10 s | Pairs on serving worker |
|---|---:|---:|---:|---:|---:|---:|
| Control | 72,000 | 72,000 | 71,997 | 8,304 | 14,720 | 70,890 |
| Validation | 72,000 | 72,000 | 71,989 | 8,350 | 12,126 | 70,496 |
| Serialized | 36,000 | 36,000 | 35,991 | 4,433 | 7,012 | 35,366 |
| Long | 72,000 | 72,000 | 71,996 | 9,360 | 15,045 | 70,721 |
| Check A | 36,000 | 36,000 | 35,999 | 4,011 | 6,063 | 35,203 |
| Check B | 36,000 | 36,000 | 35,997 | 5,014 | 7,022 | 35,360 |

### Free scheduling

The numbers are medians of per-seed, per-repetition measurements. Percentiles
use completed streams and are in seconds. Within 10 s counts completions with
TTFT at most 10 s over all submissions. RPS includes draining. Failures include
context exhaustion and timeouts. Both counts are totals across repetitions,
with 72,000 submissions per row for Control, Validation and Long. The other
three groups have 36,000 submissions each.

| Workload | Version | Policy | p50 | p95 | p99 | Within 10 s | Completed | RPS | Output tok/s | Failures | Timeouts |
|---|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| Control | Base | Simple | 0.462 | 156.9 | 1722.0 | 78.00% | 99.45% | 0.251 | 90.1 | 600 | 216 |
| Control | Base | Demand | 0.459 | 320.1 | 1986.9 | 78.94% | 99.45% | 0.253 | 91.0 | 384 | 0 |
| Control | Warm | Simple | 0.462 | 285.1 | 1829.6 | 78.04% | 99.45% | 0.251 | 90.1 | 592 | 208 |
| Control | Warm | Demand | 0.456 | 408.1 | 1733.6 | 79.43% | 99.45% | 0.253 | 91.0 | 384 | 0 |
| Control | Both | Simple | 0.462 | 1110.4 | 2673.6 | 75.58% | 99.45% | 0.251 | 90.1 | 596 | 212 |
| Control | Both | Demand | 0.455 | 531.4 | 2270.2 | 78.98% | 99.45% | 0.254 | 91.0 | 384 | 0 |
| Validation | Base | Simple | 0.484 | 47.8 | 147.9 | 80.08% | 99.67% | 0.258 | 95.5 | 248 | 0 |
| Validation | Base | Demand | 0.481 | 60.5 | 188.3 | 82.84% | 99.67% | 0.258 | 95.5 | 248 | 0 |
| Validation | Warm | Simple | 0.486 | 49.3 | 137.3 | 80.10% | 99.67% | 0.258 | 95.5 | 248 | 0 |
| Validation | Warm | Demand | 0.481 | 56.0 | 155.9 | 82.95% | 99.67% | 0.258 | 95.5 | 248 | 0 |
| Validation | Both | Simple | 0.486 | 50.7 | 148.5 | 80.04% | 99.67% | 0.258 | 95.5 | 248 | 0 |
| Validation | Both | Demand | 0.482 | 55.8 | 137.8 | 82.85% | 99.67% | 0.258 | 95.5 | 248 | 0 |
| Serialized | Base | Simple | 0.579 | 66.9 | 210.2 | 78.39% | 99.53% | 0.246 | 87.8 | 168 | 0 |
| Serialized | Base | Demand | 0.570 | 75.1 | 807.3 | 80.13% | 99.53% | 0.256 | 92.6 | 168 | 0 |
| Serialized | Warm | Simple | 0.596 | 68.4 | 204.9 | 78.43% | 99.53% | 0.246 | 87.8 | 168 | 0 |
| Serialized | Warm | Demand | 0.572 | 62.3 | 211.4 | 80.65% | 99.53% | 0.256 | 92.4 | 168 | 0 |
| Serialized | Both | Simple | 0.584 | 69.0 | 214.0 | 78.28% | 99.53% | 0.246 | 87.8 | 168 | 0 |
| Serialized | Both | Demand | 0.584 | 61.6 | 175.6 | 80.92% | 99.53% | 0.256 | 92.4 | 168 | 0 |
| Long | Base | Simple | 0.470 | 350.7 | 1179.2 | 77.66% | 99.53% | 0.259 | 91.1 | 369 | 3 |
| Long | Base | Demand | 0.460 | 622.2 | 1807.8 | 80.44% | 99.53% | 0.259 | 91.1 | 368 | 2 |
| Long | Warm | Simple | 0.470 | 342.1 | 1340.0 | 77.42% | 99.53% | 0.259 | 91.1 | 369 | 3 |
| Long | Warm | Demand | 0.462 | 678.1 | 1601.5 | 79.76% | 99.53% | 0.259 | 91.1 | 368 | 4 |
| Long | Both | Simple | 0.472 | 256.0 | 1308.7 | 77.61% | 99.53% | 0.259 | 91.1 | 369 | 3 |
| Long | Both | Demand | 0.467 | 149.8 | 1112.2 | 79.90% | 99.53% | 0.259 | 91.1 | 368 | 2 |
| Check A | Base | Simple | 0.482 | 51.5 | 136.9 | 80.50% | 99.57% | 0.265 | 95.3 | 140 | 0 |
| Check A | Base | Demand | 0.472 | 63.5 | 164.3 | 82.08% | 99.57% | 0.266 | 95.3 | 140 | 0 |
| Check A | Warm | Simple | 0.481 | 52.5 | 139.8 | 80.48% | 99.57% | 0.265 | 95.3 | 140 | 0 |
| Check A | Warm | Demand | 0.474 | 54.2 | 142.3 | 82.66% | 99.57% | 0.265 | 95.3 | 140 | 0 |
| Check A | Both | Simple | 0.479 | 51.4 | 140.4 | 80.43% | 99.57% | 0.265 | 95.3 | 140 | 0 |
| Check A | Both | Demand | 0.479 | 54.3 | 136.2 | 82.97% | 99.57% | 0.265 | 95.3 | 140 | 0 |
| Check B | Base | Simple | 0.510 | 68.3 | 246.2 | 77.72% | 99.53% | 0.263 | 98.1 | 180 | 0 |
| Check B | Base | Demand | 0.504 | 217.5 | 1308.3 | 79.56% | 99.53% | 0.268 | 99.9 | 180 | 0 |
| Check B | Warm | Simple | 0.518 | 66.5 | 245.0 | 78.04% | 99.53% | 0.263 | 98.1 | 180 | 0 |
| Check B | Warm | Demand | 0.500 | 134.3 | 873.5 | 79.73% | 99.53% | 0.268 | 100.0 | 180 | 0 |
| Check B | Both | Simple | 0.509 | 65.1 | 239.3 | 77.67% | 99.53% | 0.263 | 98.1 | 180 | 0 |
| Check B | Both | Demand | 0.500 | 154.6 | 871.4 | 79.78% | 99.53% | 0.268 | 99.9 | 180 | 0 |

### Sensitivity and interpretation

The warm change removes a large fictitious backlog. The additional stall
estimate helps most when long decodes actually block placement. In the Long
series it reduced mean absolute error relative to Warm in **all six seeds**,
including on the actual serving worker. For slow responses the mean signed
error still reached −211 s. The proxy cannot know when a generation will
stop, which competing requests will arrive or which placement will win.

On Validation the incremental gain is concentrated in one seed. Serving-worker
MAE increased from 11.46 to 11.65 s. On Check A, primary MAE increased from
7.68 to 7.71 s. The changes do not consistently improve typical traffic.
On Serialized, the p95 absolute error also rose slightly.

**Tail risk.** On Control, Demand p99 rose from 1,987 s (Base) and 1,734 s
(Warm) to 2,270 s (Both). The final p99 was lower in only 4 of 12 comparisons
with Warm. Even Simple, which ignores both adjustments for routing, varied
substantially. On Long, p99 improved in only 5 of 12 comparisons with Warm
despite the lower median. Better estimates alone do not guarantee faster
execution. Named streams still re-evaluate ready peers at admission. A new
forecast for a sleeping model cannot free memory earlier. These runs do not
measure automatic choices between local and cloud models.

For continuity, the earlier harness included a rolling lane median and used a
120 s drain budget. Repeating Control under those assumptions gave Demand
p99 of 1,870 / 2,270 / 2,294 s (Base / Warm / Both), and slow-response MAE
of 311.76 / 310.89 / 294.65 s on identical decisions. Keep these results
separate from the table. The corrected harness is used for all six series.

The historical planner simulation using the same control inputs and common
Simple placements had 62.90% within 10 s for Demand and 78.37% for Simple.
On the original hardware, the corresponding shares were 60.87% and 72.77%.
The historical replay reverses the paper's throughput ordering. The Go
baseline suggests a substantial Demand improvement under this simulated
workload. It does not establish a hardware speedup or a general throughput
advantage. Validate the new default under representative hardware load
before relying on its tail latency.
