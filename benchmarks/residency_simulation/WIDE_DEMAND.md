# Multi-GPU contention and SLO attainment

Use Demand when the ten-second share and long waits for multi-GPU requests
matter more than subsecond response and keeping single-GPU copies hot.
There is no general throughput win. Watch per-model queue times, particularly
for long streams on models with little spare KV capacity.

For the subsequent analysis of standby wakes and queue contention see
[the local standby experiment](STANDBY_REPLAY.md).

## Why the baselines cross

The v3 replication package contains six hardware baselines. All percentages
below use 18,000 offered requests per policy. Count only successful streams
that meet the target. An interrupted stream misses even a first-token target.
Times start at submission. The last two columns require the complete response.

| Paper hardware | TTFT ≤100 ms | ≤1 s | ≤10 s | ≤600 s | TTLT ≤10 s | ≤600 s |
|---|---:|---:|---:|---:|---:|---:|
| Demand | 0.94% | 47.87% | 60.76% | 91.61% | 37.59% | 91.57% |
| LRU | 1.24% | 46.23% | 60.43% | 91.48% | 39.32% | 91.41% |
| Simple | 2.11% | 55.41% | 72.36% | 95.81% | 48.66% | 95.77% |
| NoSleep | 0.04% | 21.38% | 25.71% | 83.90% | 17.43% | 83.61% |
| KServe | 30.87% | 55.28% | 57.30% | 81.06% | 37.57% | 80.88% |
| Ray Serve | 32.68% | 67.44% | 68.46% | 80.94% | 48.69% | 80.82% |

In the archived benchmark source, `benchmark/benchmark_anontool.py`
sets `max_replicas=1` for Ray and `maxReplicas: 1` for KServe. Both
could scale to zero. The [Ray router](https://github.com/ray-project/ray/blob/master/python/ray/serve/_private/request_router/pow_2_router.py)
can compare two candidates and the [Knative Activator](https://knative.dev/v1.23-docs/serving/load-balancing/)
can distribute traffic among available pods. These links explain the
mechanisms in upstream versions. In the archived setup, a choice between
several replicas of the same deployment cannot explain the early advantage.
Initial placement and compilation cache coverage could differ across
systems despite the common warmup. Three single-device models account for 98.6% of
Ray's 5,882 and 98.2% of KServe's 5,556 first tokens within 100 ms.
The preceding telemetry is consistent with already resident copies.
It cannot prove which process handled an individual request. At ten
seconds Ray and Simple differ by just five *completed* streams.

At 600 seconds Simple has 2,676 more first-token successes than Ray and
2,656 more than KServe. The two-device model M1 accounts for 2,671 and
2,643 of those differences. On M1 the first token arrived after the last
submission of the corresponding traffic pattern for 1,919 of 2,243
successful Ray streams and 2,395 of 2,474 successful KServe streams,
compared with 285 of 3,527 on Simple.

Even with zero queueing, the minimum prompt length divided by its model's
prefill rate gives 196.8 ms across the control and balanced workloads.
Moving work between workers cannot recover the 100 ms baseline in that
simulation. [A second service model](SERVICE_SENSITIVITY.md) checks
sensitivity to this limitation. Neither service model establishes the
relative performance of real frameworks on today's hardware.

## Placement decision

When a single-GPU model already has a long-running lease on one worker,
a second copy on another worker can keep both unavailable for a
two-device model. In a development trace (seed 439, mixed), the first
worker taking an extra copy looked useful with five requests waiting.
The other worker already had a 914-second-old stream. A two-device request
arrived 15 seconds later and waited over 1,300 seconds. A scheduler
cannot see that next arrival. It can observe the existing lease and
recent requests for models that need multiple devices.

The [Demand rules](../../logos-orchestrator/docs/ettft-scheduling.md)
use those observations to defer expansion. They also allow a
long-waiting multi-GPU wake to win against idle, sleepable residents
at a smaller margin. No rule interrupts a stream. In a separate
instrumented pass over balanced seeds 498–500, 214 distinct waiting
requests encountered the peer guard. The reduced wake margin passed
296 checks and 1,951 speculative choices were skipped. These are
eligibility checks and can repeat before dispatch. The same seeds
with full reload saw 188 guarded requests and zero reduced-margin
wake decisions.

We tested queue pressure, shorter deferrals, restricting speculation
and different time limits on development seeds. For instance, capping
deferral at twice the single-device cold load time on seeds 474–479
reduced M5 p99 from 180 to 57 seconds, but increased M1 p99 from 95 to
907 seconds. Queue waits above 600 seconds rose from 3 to 221 in 36,000
submissions. All six shorter alternatives raised pooled p99 on those
seeds. With sparse M1 traffic the same time cap helped pooled p95
(24.71 to 19.85 seconds) but increased waits over 600 seconds from
23 to 37 in 30,600 submissions. These exploratory variants remain
outside the scheduler.

## Paired simulation

The real Go registry uses two virtual workers with two devices each.
Simple and Before are built from `09e88968e`. After uses Demand at `f577a8def`.
All three builds see the same worker status timestamps on the virtual
clock. Earlier versions of the driver omitted that timestamp,
which could suppress pressure-driven Simple replicas. The TPOT slowdown
histogram remains unmodeled. Use these comparisons for the code change.

For a given workload and seed, all arms have the same arrivals, initial
placements, prompt lengths and decode lengths. The balanced workload
has four profiles of 1,500 jobs on each of twelve fresh seeds. Sparse
retains a quarter of M1 arrivals at the original times on twelve other
seeds. Reload uses the corresponding jobs without sleep, a three-second
release interval and measured cold-start costs. Sensitivity reuses the
balanced schedule with prefill drawn per request using only LRU seed 42.
Long increases decode stress on another twelve seeds. The historical
control uses 18,000 inputs on seeds 42–44 and three executions of each.
[Control lengths](PAPER_REPLAY.md) include 294 substitutions.

Percentiles use successful first content tokens. Each failure also counts
as a missed SLO. Timeouts at one hour are included in failures. Rates
divide completions by the sum of profile durations including the drain.
An activation is an add or wake, counted per 1,000 submissions.

| Scenario | Arm | TTFT p50 / p95 / p99 s | ≤1 s | ≤10 s | ≤600 s | Failed / timeout | Activations | Completed/s |
|---|---|---|---:|---:|---:|---:|---:|---:|
| Balanced, 3 × 72,000 | Simple | 0.499 / 64.29 / 217.64 | 57.77% | 79.39% | 99.11% | 1,032 / 0 | 180.04 | 0.26598 |
|  | Before | 0.491 / 45.51 / 658.90 | 58.61% | 85.67% | 98.45% | 1,032 / 0 | 200.31 | 0.26694 |
|  | After | 0.510 / 35.35 / 135.87 | 56.98% | 86.07% | 99.31% | 1,032 / 0 | 213.31 | 0.26652 |
| Sparse, 3 × 61,200 | Simple | 0.417 / 28.85 / 331.64 | 76.57% | 89.54% | 98.89% | 972 / 0 | 140.02 | 0.21883 |
|  | Before | 0.407 / 24.30 / 401.07 | 82.20% | 92.61% | 98.80% | 972 / 0 | 97.83 | 0.22076 |
|  | After | 0.408 / 19.36 / 195.92 | 81.35% | 92.90% | 99.31% | 972 / 0 | 109.90 | 0.21953 |
| Balanced reload, 3 × 72,000 | Simple | 19.486 / 264.27 / 540.37 | 40.90% | 45.82% | 98.79% | 1,032 / 0 | 69.28 | 0.26366 |
|  | Before | 19.600 / 276.00 / 964.13 | 40.91% | 45.84% | 97.81% | 1,032 / 0 | 71.25 | 0.26551 |
|  | After | 17.956 / 235.95 / 367.01 | 41.76% | 46.69% | 99.31% | 1,032 / 0 | 67.88 | 0.26473 |
| Sparse reload, 3 × 61,200 | Simple | 0.696 / 155.73 / 408.37 | 50.57% | 54.63% | 99.07% | 972 / 0 | 79.01 | 0.21486 |
|  | Before | 0.476 / 132.24 / 488.72 | 60.13% | 63.29% | 98.80% | 972 / 0 | 64.20 | 0.21945 |
|  | After | 0.465 / 141.67 / 421.93 | 62.31% | 65.26% | 99.21% | 972 / 0 | 58.57 | 0.21694 |
| Sensitivity, 3 × 72,000 | Simple | 0.515 / 63.19 / 199.23 | 60.09% | 79.88% | 99.24% | 1,032 / 0 | 181.22 | 0.26578 |
|  | Before | 0.509 / 47.97 / 687.61 | 60.55% | 85.65% | 98.38% | 1,032 / 0 | 201.41 | 0.26675 |
|  | After | 0.526 / 34.61 / 139.96 | 59.65% | 86.23% | 99.30% | 1,032 / 0 | 214.26 | 0.26624 |
| Long, 3 × 72,000 | Simple | 0.470 / 218.02 / 2,181.14 | 61.39% | 78.12% | 95.50% | 1,990 / 913 | 146.94 | 0.24814 |
|  | Before | 0.472 / 84.36 / 1,561.52 | 61.07% | 84.09% | 96.40% | 1,791 / 714 | 172.35 | 0.24920 |
|  | After | 0.491 / 62.64 / 1,206.96 | 58.90% | 84.02% | 97.59% | 1,356 / 279 | 186.90 | 0.24782 |
| Control, 3 × 18,000 | Simple | 0.467 / 687.60 / 2346.69 | 61.76% | 76.06% | 93.84% | 446 / 158 | 125.72 | 0.24671 |
| | Before | 0.467 / 101.92 / 1443.87 | 61.63% | 82.46% | 96.78% | 288 / 0 | 155.69 | 0.24804 |
| | After | 0.472 / 73.38 / 1186.12 | 61.06% | 82.91% | 97.59% | 288 / 0 | 161.43 | 0.24747 |

Each scenario was run three times on the same inputs. Comparing
pooled results within each balanced seed, After improved both p95 and
p99 on all twelve seeds against Before. It won ten seeds at ten seconds
and none at one second. It lost throughput on nine seeds. The increase
in activations came from wakes. Full adds per thousand went from 1.03
to 0.96. Across the three executions, balanced p99 ranged from 198.9
to 241.0 seconds for Simple, 653.9 to 667.0 for Before and 135.5 to
136.7 for After.

With sparse two-device traffic and full reloads, After improved p95
against Before in only four seeds. Its pooled p99 was 13.6 seconds
above Simple. With long responses After reduced timeouts from 714 to
279, but the ten-second share fell slightly and throughput decreased.
Under the alternative service model the 100 ms shares were 2.46%,
2.42% and 2.43%. This still leaves most of the gap to the hardware
results for Ray and KServe unexplained.

### Which requests paid for the improvement?

On balanced traffic queue waits over ten minutes fell from 2,299 to 456
(Simple 871) across the three executions. M1 p99 fell from 1,146
to 658 seconds (Simple 870). M5 p99 rose from 14.5 to 291.7 seconds
(Simple 189.4). M5's ten-second share fell from 96.17% to 89.36%.
All policies had the same 344 M5 context failures on each execution.
The change redistributes waiting. It cannot guarantee fairness.

### Prediction error with free scheduling

The forecast and first content token share the same pre-admission time
origin. Use positive forecasts with observed tokens. The first table uses
`estimate_s` for the predicted provider. Missing pairs count against
coverage. Values are seconds. Routing changes the states observed,
so these errors describe [free scheduling](SCHEDULER_REPLAY.md), separate
from testing two estimators on fixed routes.

| Balanced | Bias | Median absolute | MAE | p95 absolute | Missing pairs |
|---|---:|---:|---:|---:|---:|
| Simple | -0.16 | 0.005 | 15.19 | 57.43 | 156 |
| Before | -8.05 | 0.005 | 13.95 | 34.94 | 136 |
| After | -0.14 | 0.005 | 9.31 | 27.72 | 132 |

The lease can end up on a different worker. For the worker that
actually served the stream, `served_s` uses that worker's forecast
recorded before admission. It can be unavailable even when the predicted
provider had a positive forecast. All 216,000 submissions remain in the
coverage denominator for each arm.

| Balanced | Bias | MAE | p95 absolute | Missing pairs |
|---|---:|---:|---:|---:|
| Simple | −2.54 | 14.18 | 53.02 | 2,781 |
| Before | −5.12 | 15.37 | 37.41 | 2,925 |
| After | +2.06 | 10.80 | 29.33 | 3,267 |

For `estimate_s`, deterministic prefill makes the median error unrealistically small. With
the alternative service model it was 0.305 / 0.297 / 0.311 seconds,
and p95 absolute error was 57.42 / 35.36 / 27.06 seconds.

## Direct Dev check

Two isolated Go registry builds, one per revision, ran ahead of the same
installed inference transport on Dev. The older build also ran Simple.
We verified each binary and policy, used a named local 0.5B model, fed
back worker status and held each real admission lease through stream end.
The installed service remained on Simple. A preliminary warm probe with
expired authentication was discarded before timing, then the experiment
used fresh credentials per group. The measured warmup took 68.27 seconds.
We released the temporary lane and confirmed no active or waiting work
and no remaining loaded lane after the experiment.

Run three rotations (After/Simple/Before, Before/After/Simple,
Simple/Before/After), with fresh registries per group. Issue synthetic
streams at 0, 1.6, 3.8, 3.87, 3.95 and 4 seconds with output caps of 48,
100, 128, 44, 80 and 96. Inputs were 136–825 tokens. Every policy
generated 1,105 tokens over 18 successful streams. Measure just before
Go admission to first nonempty streamed content or reasoning. Require
HTTP 200 and stream completion. Exclude warmup and pauses.

| Arm | TTFT p50 / p95 / p99 ms | ≤100 ms | ≤1 s |
|---|---|---:|---:|
| Simple | 87.9 / 119.2 / 140.9 | 16/18 | 18/18 |
| Before | 87.9 / 122.6 / 131.1 | 16/18 | 18/18 |
| After | 87.4 / 145.0 / 153.0 | 15/18 | 18/18 |

One warm worker had 29 slots for at most four concurrent requests.
No multi-worker choice, eviction or peer deferral occurred. This
adapter supplied no positive TTFT forecasts. The small sample and
second admission through the installed service preclude a speedup
claim. Earlier [real switching tests](PLACEMENT_REPLAY.md) used prior
builds. Automatic placement on Metal remains unsupported.

## Reproduce the simulation

Use Bash from the repository root, the Go toolchain for the orchestrator
and Python 3.13 or 3.14. Set `PACKAGE` to the extracted v3 artifact
described in [the historical replay](PAPER_REPLAY.md). The overlays supply
each runtime and corresponding unit tests while retaining the same driver.
Use fresh directories and keep raw files local.

```bash
set -eu
export GOMAXPROCS=1
export OUT="$(mktemp -d)"
python3 - <<'PY'
import json, os, subprocess
from pathlib import Path
out = Path(os.environ["OUT"]).resolve()
folder = Path("logos-orchestrator/go/worker")

def build_inputs(name, revision, files, exclude=()):
    changes = {str((folder / f).resolve()): "" for f in exclude}
    for stem in files:
        src = folder / (stem + ".go")
        dst = out / (name + "-" + src.name)
        dst.write_bytes(subprocess.check_output(["git", "show", revision + ":" + str(src)]))
        changes[str(src.resolve())] = str(dst)
    (out / (name + ".json")).write_text(json.dumps({"Replace": changes}))

build_inputs("before", "09e88968e",
             ["cold", "eviction", "queue_placement", "replication", "residency",
              "eviction_test", "queue_placement_test"], ["wide_demand_test.go"])
build_inputs("after", "f577a8def", ["replication", "wide_demand_test"])
PY
(
  cd logos-orchestrator/go
  for arm in before after; do
    go test -mod=readonly -overlay="$OUT/$arm.json" -c -o "$OUT/$arm" ./worker
  done
)
compare_workload() {
  local scenario=$1 first=$2 last=$3
  shift 3
  local base="$OUT/$scenario" generator=switch_replay i
  local -a seeds=()
  for ((i=first; i<=last; ++i)); do seeds+=(--seed "$i"); done
  if [[ $1 == --prepare ]]; then generator=current_replay; fi
  python3 -m "benchmarks.residency_simulation.$generator" --package "$PACKAGE" \
    --out "$base/before" "${seeds[@]}" "$@"
  mkdir "$base/after"
  cp "$base/before/"*-demand.in.json "$base/after/"
  for arm in before after; do
    for f in "$base/$arm/"*.in.json; do
      LOGOS_REPLAY_PATH="${f%.in.json}" "$OUT/$arm" -test.run='^TestPaperReplay$' -test.v \
        > "${f%.in.json}.log"
    done
  done
  python3 -m benchmarks.residency_simulation.scheduler_summary \
    --variant "Before=demand:$base/before" --variant "Simple=simple:$base/before" \
    --variant "After=demand:$base/after" --out "$base/summary.json"
}
compare_workload balanced 498 509 --standby
compare_workload sparse 510 521 --standby --rare
compare_workload reload 498 509 --unload 3
compare_workload scarce 510 521 --unload 3 --rare
compare_workload sensitivity 498 509 --standby --lru-service
compare_workload long 522 533 --prepare --workload long
compare_workload control 42 44 --prepare --workload control
```

Read `variants.*.pooled`, `by_seed`, `by_pattern` and `by_model` in each
`summary.json`. Check `input_sha256_excluding_policy` across repetitions.
Run the block in a fresh shell three times. For each policy and
scenario concatenate the three sets of output rows before computing
percentiles. Sum counts and durations across repetitions. For paired
wins, pool within each seed first. Each repetition uses the same
inputs. Ordering of concurrent Go events can change placements, even
with one scheduler thread.
