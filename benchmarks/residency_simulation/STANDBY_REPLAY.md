# When should a local standby wake?

[Multi-GPU contention](WIDE_DEMAND.md) identified a cost of protecting
the two-device model M1. Even when M5, a single-device model, already
has a long stream on one worker, another request can benefit from a
second copy. Starting it on a different worker can block M1 on both.
We looked for opportunities to improve service on the worker that
already has a serving copy. No experiment uses future arrivals, actual
remaining stream lengths or an interrupted active stream to make a
decision.

## Follow-up experiments on the queue

The archived workload has no per-request output cap. The request path
uses a context allowance with a default output reserve and a buffer.
The reserve cannot bound actual generation time. We tested two proposed
ways to protect the two-device model without relying on future lengths.

* **Overflow for short requests.** Assign an explicit limit of 128 output
  tokens independently before replay to 33,331 of 66,600 requests on
  development seeds 474–479 and 486–491. Clip the responses identically
  in both arms. With a time budget based on historical decode costs,
  50 requests bypassed replica deferral and 13 activations depended on
  the exception. Balanced p99 changed from 58.61 to 58.55 seconds,
  compared with 57.25 on repeating the reference alone. Sparse p99
  changed from 155.35 to 155.56. The same rule admitted no short
  overflow on the original inputs. A percentile of observed decode
  times cannot guarantee a deadline.
* **A temporary admission pause.** After a multi-device wait of one
  planning cycle, prefer diverting new single-device work from the
  worker estimated to finish first. Use service observations, lease age
  and a context horizon as proxies for remaining work. End the pause
  after at most four cycles and include an equal cooldown. Requiring
  another warm copy with headroom resulted in only four opportunities
  to redirect on 36,000 balanced submissions. Allowing pauses without
  a ready alternative lowered the ten-second share from 86.52% to 83.28%
  and increased activations from 223 to 249 per thousand.

We rejected both exceptions. In a separate diagnostic, 164 of 165 M5
successes with over 100 seconds of registry waiting already faced a
preempted stream at the head of the engine queue. Active KV and the
prefix needed to resume it would have used a median 103.18% of the KV
budget. The registry booking limit never bound. Ignoring the engine
queue cut the admission p99 from 175 to 6 seconds, but first-content
p99 moved from 180 to 181 seconds. A separate sensitivity preserving
FIFO and changing the simulated resume threshold from 90% to 99%
also left p99 high (175 vs 179 seconds). The
[vLLM 0.32 scheduler](https://github.com/vllm-project/vllm/blob/v0.32.0/vllm/v1/core/sched/scheduler.py#L1183-L1190)
can also stop scheduling when KV allocation fails and
[returns a preempted request to the front](https://github.com/vllm-project/vllm/blob/v0.32.0/vllm/v1/core/sched/scheduler.py#L1493-L1494).
The virtual engine approximates this behavior. The diagnostic does not
establish how often it occurs on real hardware.

### Where the extra activations came from

On 72,000 development submissions (474–485), starting from `09e88968e`,
activations per thousand were 208.99 initially, 216.35 with only the
reduced wake margin, 211.72 with only peer protection and 216.82 with
both. Of the 564 additional activations, 460 were regular placements
and 104 were speculative. M1 accounted for 455 additional activations.
The number of activations with no subsequent admission rose only
from 300 to 304. The increase was mostly useful work.


## Local standby experiment

A speculative wake normally needs less evidence on a worker already
serving that model than on a different worker. Test the same four-request
pressure floor as a remote standby only for a sleeping sibling of a
serving single-device model. Require Demand with deduplication, recent
calibrated multi-device demand and no registry waiter for the single-device
model. Pressure sums the larger of bookings or reported running plus
waiting requests on each serving lane. A first copy and a cold add
remain eligible as before.

In the instrumented run over seeds 474–485, this reduced activations
from 216.82 to 205.67 per thousand. Completed lane lifetimes with no
admissions fell from 304 to 114. Ten-second success rose from 86.00%
to 86.27%. The rule helped nine of twelve seeds at that deadline.

### Paired results

“PR 1” is Demand at `09e88968e`. Simple uses the same revision.
“PR 2” is Demand at `f577a8def`. “Standby” adds the four-request
floor described above. All use the same Go replay driver. Samples are
offered requests **per arm**. Three runs reuse the same inputs.
The calibrated service model varies prefill time on the same balanced
arrivals. Percentiles use successful first-content times from submission.
A failed stream counts as a miss at every threshold. Throughput divides
completed requests by the sum of the virtual run durations.

| Load | Policy | p50 / p95 / p99 s | ≤1 s | ≤10 s | Activations / 1k | Completed/s | Failures / timeouts |
|---|---|---|---:|---:|---:|---:|---:|
| Balanced, 3 × 72,000 | Simple | 0.487 / 67.66 / 400.44 | 58.62% | 79.97% | 178.52 | 0.2606 | 864 / 0 |
| | PR 1 | 0.495 / 38.19 / 513.74 | 58.37% | 86.23% | 206.67 | 0.2612 | 864 / 0 |
| | PR 2 | 0.507 / 29.33 / 85.19 | 57.16% | 86.91% | 216.52 | 0.2592 | 864 / 0 |
| | Standby | 0.505 / 29.09 / 91.80 | 57.41% | 87.16% | 207.94 | 0.2585 | 864 / 0 |
| Calibrated, 3 × 72,000 | PR 2 | 0.524 / 29.93 / 91.12 | 60.04% | 86.92% | 216.75 | 0.2585 | 864 / 0 |
| | Standby | 0.515 / 28.43 / 86.47 | 60.54% | 87.35% | 207.94 | 0.2588 | 864 / 0 |
| Sparse M1, 61,200 | PR 2 | 0.407 / 16.24 / 214.26 | 82.67% | 93.38% | 103.82 | 0.2236 | 280 / 0 |
| | Standby | 0.407 / 16.05 / 205.52 | 82.83% | 93.47% | 99.30 | 0.2237 | 280 / 0 |
| Long, 3 × 72,000 | PR 2 | 0.479 / 159.71 / 1809.31 | 60.32% | 82.52% | 165.36 | 0.2423 | 1,399 / 196 |
| | Standby | 0.477 / 150.21 / 1847.62 | 60.53% | 82.88% | 159.83 | 0.2424 | 1,399 / 196 |
| Control, 3 × 18,000 | PR 2 | 0.472 / 73.38 / 1186.12 | 61.06% | 82.91% | 161.43 | 0.2475 | 288 / 0 |
| | Standby | 0.476 / 64.68 / 1112.80 | 60.83% | 83.32% | 160.24 | 0.2475 | 288 / 0 |

Ten-second success improved on 9 of 12 seeds under both prefill models.
A paired bootstrap of the balanced gains (20,000 draws, four seeds per
archived start, keeping repeats and traffic patterns together) gives a
central 95% range of +0.02 to +0.48 percentage points. The calibrated
range is +0.16 to +0.66. These describe sensitivity to the seed mix.
The control reuses paper inputs. It is not an independent hardware test.
Without sleep the new condition cannot fire. On a single paired pass
with full reloads the balanced ten-second share was 46.32% vs 46.22%
and sparse M1 was 66.36% vs 66.46%. Execution order alone can move
the results.

### Delays under sustained load

The 22 fewer balanced first-token successes by 600 seconds all came
from M5 in the Mixed pattern of seed 545. Eleven requests waited over
ten minutes on each Standby repetition, compared with one of three PR 2
repetitions. An additional M5 copy was present in the two faster runs.
In instrumented repeats the stalled worker either had no spare lane
slot (eight occupied, so sleep alone could not admit a new process)
or missed an earlier chance to wake the sleeping sibling. The later
queue then waited behind a preempted stream. This is a risk for any
rule that waits for high pressure before adding capacity.

The hypothetical alternative of freeing an idle neighbor earlier,
when engine pressure and a waiting request persisted for the duration
of a cold start, eliminated those eleven waits in all three focused
replays. In that pattern M5 p99 went from 655 to 72–74 seconds.
M2, M3 and M4 p99 all increased and the seed required about 10% more
wakes. That extra reclaim path is excluded.

At the model level, Standby improved ten-second success for M1 from
59.98% to 61.88% in the balanced run. For M5 it fell from 91.78% to
90.85% and p99 rose from 217 to 239 seconds. The arrival-time forecast
for the predicted provider had bias / mean absolute error / p95 absolute
error of −0.04 / 5.71 / 22.89 seconds for PR 2 and +0.35 / 6.22 / 22.97
for Standby (147 and 149 missing pairs). Grouped by actual serving worker instead, the two pre-admission
forecasts had MAE of 6.55 and 7.42 seconds with 3,424 and 3,666
missing pairs. Under the calibrated service
model M5 p99 instead decreased from 240 to 232 seconds and the predicted provider’s
mean absolute error fell from 6.41 to 6.20 seconds. The estimator code
is identical. Changed routes and queue states affect these comparisons.

### Narrower alternatives

“Idle” defers the speculative wake only at zero cluster pressure.
“Solo” also defers with one outstanding request. “Local” exempts a
worker with bookings for the corresponding model from the four-request
rule. On the difficult seed, Idle avoided the eleven waits in all three
replays. Solo reproduced them in all three. On the original control,
Idle improved p95 / p99 to 68 / 1,114 seconds. Solo increased them to
86 / 1,544 seconds. Seed 545 was used for diagnosis, so the final
comparison uses separate inputs.

### Final comparison and choice

Keep **Standby**. It reduces speculative work and improves completion
within the ten-second first-token target across load types. Do not rely
on a p99 or throughput improvement. The test uses twelve new seeds per
input family with three repetitions of the same four traffic patterns.
We compare all candidates here, so the ranking is exploratory. The
calibrated pass shares inputs with the balanced pass.

| Load | Policy | p50 / p95 / p99 s | ≤1 s | ≤10 s | Activations / 1k | Completed/s | Failures / timeouts |
|---|---|---|---:|---:|---:|---:|---:|
| Balanced, 3 × 72,000 | Simple | 0.511 / 73.09 / 527.78 | 56.51% | 77.48% | 183.21 | 0.2581 | 1,032 / 0 |
| | PR 1 | 0.500 / 46.45 / 785.53 | 57.73% | 85.35% | 207.09 | 0.2587 | 1,032 / 0 |
| | PR 2 | 0.527 / 36.20 / 154.81 | 55.52% | 85.41% | 221.66 | 0.2558 | 1,032 / 0 |
| | Standby | 0.522 / 35.50 / 143.39 | 55.97% | 85.70% | 211.27 | 0.2560 | 1,032 / 0 |
| | Idle | 0.524 / 35.73 / 153.05 | 55.53% | 85.58% | 219.31 | 0.2558 | 1,032 / 0 |
| | Solo | 0.524 / 35.44 / 143.54 | 55.66% | 85.76% | 215.29 | 0.2560 | 1,032 / 0 |
| | Local | 0.529 / 36.02 / 157.36 | 55.33% | 85.61% | 220.14 | 0.2558 | 1,032 / 0 |
| Calibrated, 3 × 72,000 | PR 2 | 0.546 / 35.93 / 154.53 | 58.42% | 85.60% | 220.67 | 0.2558 | 1,032 / 0 |
| | Standby | 0.539 / 35.65 / 156.07 | 58.81% | 85.88% | 211.17 | 0.2558 | 1,032 / 0 |
| Sparse M1, 3 × 61,200 | Simple | 0.414 / 22.11 / 144.51 | 77.21% | 90.43% | 141.60 | 0.2295 | 876 / 0 |
| | PR 2 | 0.407 / 17.32 / 180.81 | 82.51% | 93.33% | 104.17 | 0.2295 | 876 / 0 |
| | Standby | 0.407 / 15.89 / 174.66 | 83.01% | 93.49% | 97.80 | 0.2298 | 876 / 0 |
| Long, 3 × 72,000 | Simple | 0.475 / 1064.55 / 2354.37 | 60.87% | 75.00% | 121.79 | 0.2389 | 2,006 / 558 |
| | PR 1 | 0.476 / 826.71 / 2167.72 | 60.32% | 80.67% | 155.12 | 0.2418 | 1,473 / 29 |
| | PR 2 | 0.479 / 892.08 / 2361.05 | 60.40% | 80.45% | 150.38 | 0.2411 | 1,537 / 85 |
| | Standby | 0.481 / 788.16 / 2268.32 | 60.05% | 80.72% | 149.70 | 0.2414 | 1,452 / 0 |

Compared with PR 2 on the final balanced inputs, Standby reduced
activations on all twelve seeds (2,245 fewer overall, almost entirely
wakes). It improved ten-second success on ten seeds (628 additional
hits), p95 on seven and p99 on three. The central 95% paired bootstrap
ranges for the changes are −14.12 to −7.11 activations per thousand,
+0.03 to +0.52 percentage points at ten seconds and −52.84 to +0.33
seconds for pooled p99. For the latter, recompute both pooled quantiles
inside each resample. The median change across individual seed p99s
was +0.012 seconds. With calibrated service, p99 instead rose 1.53
seconds. Solo slightly improved the balanced ten-second share further,
but needed more wakes and fared worse on the control. Local avoided the
eleven waits on the original problem seed, but its final balanced p99
was higher and it saved just 1.52 activations per thousand.

Balanced registry waits over 600 seconds fell from 165 to 90. M1
accounted for the entire reduction (144 to 69). M5 still had 21.
M2 ten-second success fell from 94.98% to 94.60%. In the sparse
profile, only 34.28% of M1 submissions met the ten-second target.
The pooled result can obscure delays for an individual model. The long
stress run lost 0.35 percentage points at one second, and the 85 PR 2
timeouts occurred in just one repetition. The earlier long runs saw
196 timeouts under both policies. No wait bound follows from this rule.

On the final balanced set the predicted provider's bias / mean absolute
error / p95 absolute error in seconds changed from +0.31 / 9.31 / 29.16
to +0.56 / 8.59 / 28.19 (142 vs 144 missing pairs). The serving
worker's pre-admission figures went from +5.84 / 13.58 / 31.13 to
+3.60 / 10.46 / 30.00 (3,620 vs 3,817 missing). As before, deterministic
prefill produces an optimistic median absolute error of about 6 ms.

## Warm hardware check

A second [direct NVIDIA run](WIDE_DEMAND.md#direct-dev-check)
used the same rotated groups, inputs, caps, local transport and
first-content measurement. The isolated admission processes used PR 2
and the four-request Standby change, verified by binary digest. Simple
used the explicit policy. The installed transport remained on Simple.
Each arm completed 18/18 requests, 7,332 input and 1,105 output tokens.

| Policy | TTFT p50 / p95 / p99 ms | ≤100 ms | ≤1 s |
|---|---|---:|---:|
| Simple | 91.4 / 204.9 / 230.3 | 10/18 | 18/18 |
| PR 2 | 84.9 / 110.2 / 119.0 | 16/18 | 18/18 |
| Standby | 88.4 / 145.7 / 152.2 | 13/18 | 18/18 |

The single eligible warm worker had 29 slots and no sleeping sibling,
multi-device demand or positive forecasts. No rule fired. These small
samples check integration only. The temporary lane was released and
the idle state and policy verified. The [Metal tests](SWITCH_REPLAY.md)
used earlier builds. The measured Metal runtime lacks lane sleep.

## Reproduce the local standby comparison

Use the [same prerequisites and Bash setup](WIDE_DEMAND.md#reproduce-the-simulation).
Run that block up to and including the definition of `compare_workload`.
The two binaries it builds provide Simple, PR 1 (Before) and PR 2 (After).
From the same shell in the repository root, build the four experimental
overlays. Each uses the production registry with the indicated condition.

```bash
python3 - <<'PY'
import json, os
from pathlib import Path
out = Path(os.environ["OUT"])
overlay = json.loads((out / "after.json").read_text())
src = str(Path("logos-orchestrator/go/worker/replication.go").resolve())
code = Path(overlay["Replace"][src]).read_text()
site = "if sleeping && r.servesModel(s, model) {"
assert code.count(site) == 1
for name, limit in [("standby", 4), ("idle", 1), ("solo", 2), ("local", 4)]:
    free = "s.bookedModels[model] == 0 && " if name == "local" else ""
    change = f"""
        if r.planner.mode == "demand" && r.planner.dedup && pressure < {limit} && {free}len(r.warmQueue[model]) == 0 && r.hasWideDemand(s, model, now) {{
            return nil
        }}"""
    dst = out / (name + ".go")
    dst.write_text(code.replace(site, site + change))
    overlay["Replace"][src] = str(dst)
    (out / (name + ".json")).write_text(json.dumps(overlay))
PY
(
  cd logos-orchestrator/go
  for arm in standby idle solo local; do
    go test -mod=readonly -overlay="$OUT/$arm.json" -c -o "$OUT/$arm" ./worker
  done
)
standby_run() {
  local base="$OUT/$1" arm f
  compare_workload "$@"
  local -a variants=("Simple=simple:$base/before" "PR1=demand:$base/before" "PR2=demand:$base/after")
  for arm in standby idle solo local; do
    mkdir "$base/$arm"
    cp "$base/before/"*-demand.in.json "$base/$arm/"
    for f in "$base/$arm/"*.in.json; do
      LOGOS_REPLAY_PATH="${f%.in.json}" "$OUT/$arm" -test.run='^TestPaperReplay$' -test.v \
        > "${f%.in.json}.log"
    done
    variants+=("$arm=demand:$base/$arm")
  done
  python3 -m benchmarks.residency_simulation.scheduler_summary \
    "${variants[@]/#/--variant=}" --out "$base/local.json"
}
standby_run control 42 44 --prepare --workload control
standby_run first 534 545 --standby
standby_run calibrated 534 545 --standby --lru-service
standby_run sparse 546 557 --standby --rare
standby_run reload 534 545 --unload 3
standby_run rare-reload 546 557 --unload 3 --rare
standby_run long 558 569 --prepare --workload long
standby_run check 570 581 --standby
standby_run sensitivity 570 581 --standby --lru-service
standby_run rare 582 593 --standby --rare
standby_run stress 594 605 --prepare --workload long
```

This runs all seven arms even where the tables describe only a subset.
Keep `local.json` and the per-seed outputs for each repetition. Pool
as in the [preceding experiment](WIDE_DEMAND.md#reproduce-the-simulation).
The earlier queue diagnostics used temporary instrumentation. The
reproduction here covers scheduling with the four standby conditions.
