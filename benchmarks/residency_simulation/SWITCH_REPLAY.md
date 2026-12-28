# Model changes without sleep

## Which results apply to Metal?

In the checked worker build the [native Metal process](../../logos-workernode/logos_worker_node/metal_process.py)
does not support sleep. The bridge can expose the generic commands.
Use the actual lane capability. In six live cycles the worker reported
`sleep_mode_enabled=false` and `sleep_state=unsupported` every time.

Both [automatic placement](../../logos-orchestrator/go/worker/cold_plan.go)
and [operator load](../../logos-orchestrator/go/worker/operator_load.go)
require NVIDIA in the Go builds tested here. A normal add on the Metal
test system returned HTTP 409. Warm requests work on an already running lane.
The scheduler changes leave those platform checks in place. The worker's
per-lane VRAM was zero and the stored calibration reported less than
16 MiB for a multi-gigabyte model. The device-wide free-memory reading
changed by several GiB during each cycle. Using the stored lane number
to authorize an automatic exchange would be unsafe.

### Live single-model experiment

Three Apple Silicon workers were online. The only configured local 7B
four-bit model was available on one worker. The common larger model
exceeded available memory. We used an isolated build based on
`a6dc45a79` with a temporary manual loader restricted to that one local
model and one idle device, a memory check, one sequence, a 4,096-token
context, offline operation and no other lanes. This bypass was confined to
the lab. Automatic Metal scheduling was never enabled.

Each repetition started with no process serving the model. Time add to
successful load status and scheduler readiness, then send a named synthetic
request with 180 input and 48 output tokens. After a successful stream
and idle telemetry, delete that temporary lane. Time delete to command
acknowledgement and an empty scheduler state, separately verify a fresh
empty worker report with available memory restored, then repeat. Polling
adds up to about 250 ms per status check plus transport. Files can stay
in the OS cache. All six streams completed. The original orchestrator
and all three empty worker states were verified after cleanup.

| Seconds across six cycles | Min | Median | Max |
| --- | ---: | ---: | ---: |
| Add to ready | 25.622 | 25.849 | 25.860 |
| First non-empty content after submitting to ready model | 1.146 | 1.178 | 1.240 |
| Sum of those two measured durations | 26.792 | 27.018 | 27.061 |
| Delete to disappearance from scheduler | 0.289 | 0.304 | 0.314 |

These are manual reloads of the same model. The sum excludes pauses between
measurements. The delete time is a control-plane measurement. The separate
memory check does not establish a subsecond physical reclamation time.

## Simulated model changes

The virtual worker uses the supported NVIDIA placement contract so the
real Go planners can issue commands. It has no standby copies in this mode.
After a busy stream finishes it can receive a delete. The model still owns
the memory during unloading. Only after the unload delay does the worker
acknowledge deletion and publish free memory. An add spends a full startup
interval before the new lane is visible. The driver fails on sleep or wake,
busy deletion, reusing an occupied lane ID or GPU memory overcommit.
The tests also cover A → B → A with overlapping requests, constrained KV,
an engine queue and a one-sequence limit.

The calibrated inputs only partly model the Apple system. These comparisons
measure scheduling under the specified costs and capacity constraints.
They cannot establish automatic Metal routing performance.

* **One worker.** One simulated device has 12,124 MiB. A and B have assumed
  footprints of 5,120 and 8,192 MiB, incompatible on that device, with
  4,096 tokens per sequence and one sequence at a time. A uses the measured
  25.85 s load and 0.304 s delete. B is a hypothetical larger model with both
  durations multiplied by 1.5. Switching to B costs 39.079 s in commands
  alone. Switching to A costs 26.306 s. A sensitivity run increases the
  delete assumption to 3 s for A and 4.5 s for B.
* **Offered traffic.** Each seed alternates the initial model. Four open
  arrival schedules have 120 requests each. Bursts start a 320–768 token
  stream, then offer five requests for the other model starting 0.7 s
  later. Other schedules use exponential gaps averaging 15 s, fixed
  45 s gaps, or groups of four with changing model preference. Inputs
  range from 116 to 3,072 tokens and ordinary outputs from 32 to 256.
  The warm trials suggested about 50 ms per decode token. A uses that
  value and 850 prefill tokens/s. B uses 75 ms and 550 tokens/s.
  Prefill rates and extrapolation to long inputs are assumptions.
* **Two workers.** Resample the same paper library using the
  [placement protocol](PLACEMENT_REPLAY.md). Compare normal sleep with
  full removal on identical job schedules and the same active starting
  models. In the latter case each load uses the corresponding archived
  36.1–81.2 s cold startup and every deletion takes an assumed 3 s.
  There is no measured NVIDIA unload time for this group.

## Selection

Before running the final validation we compared the following rules on
separate seeds. The first 54,000 paper-library arrivals without sleep
(seeds 207–215) showed the trade-off. Continuing straight into a second
unload reduced p95 from 481 to 216 s. It also raised cold additions from
3,495 to 3,959 and reduced ten-second successes from 50.10% to 44.43%.
Requiring two waiters or waiting one cycle still produced over 3,900 loads.
Leaving the next unload to a normal planner pass gave 356 s p95 with
3,549 loads and 49.33% within ten seconds.

That last rule struggled when two devices had to become free at once.
On additional runs (264–275) one model had 24 timeouts, all within one
mixed schedule. Two instrumented repeats did not reproduce the timeouts.
In one repeat another load took the freed capacity in 12 of 29 cases
where the second unload was feasible. Our scarce-model experiment
(300–311) retained one quarter of two-device arrivals at unchanged times,
reducing their share from 20% to 5.88%. Of these 3,600 requests,
reference Demand timed out 25, the rule requiring another normal pass
timed out 22 and Simple timed out none.

We tried prioritizing age, reserving released capacity, relaxing the
reversible sleep ratio and limiting additional copies. A short blanket
reservation shifted delays to other models. Relaxing the sleep ratio
increased switching significantly. The chosen rule preserves that ratio
and gives a sustained cold wait a second chance. **An idle model without
sleep support can lose its score-based protection after a request has
waited through the estimated cost of two round trips.** Each round trip
costs the sum of the two cold starts, floored at the cold tenure. No
future arrivals, stream lengths or measured outcomes of the current
request enter the decision.

An additional delete requires a victim already needed in the previous
plan, updated memory, the same eligible model and lane, no active work
and a qualifying wait at dispatch. The ordinary planner still competes
for capacity. The policy cannot guarantee a maximum wait.
[Implementation and cost sources](../../logos-orchestrator/docs/ettft-scheduling.md).

## Held-out results

The reference runs Simple and Demand from `2035a47a7`. "Immediate deletes"
is the earlier candidate that continued after release without the extra
protection for full unloads. "Demand new" is the final implementation.
Use seeds 402–425 for the smaller two-model case (11,520 requests per arm),
378–389 for balanced full reload (72,000), 366–377 for scarce full reload
(61,200), and a separate 390–401 for the sleep-enabled check (72,000).
Slow includes responses over 100 s and all failures. The ten-second
column also counts all arrivals. Activations count completed adds and
wakes. No wake or sleep occurred in any full-reload experiment.

| Workload | Policy | p50 s | p95 s | p99 s | ≤10 s | Slow or failed | RPS | Fail / timeout | Add / wake / delete | Activations per 1,000 |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Two models | Simple | 47.96 | 139.98 | 198.81 | 27.16% | 18.63% | 0.0427 | 0 / 0 | 1924 / 0 / 1924 | 167.01 |
| Two models | Demand reference | 45.04 | 143.81 | 203.52 | 27.40% | 19.38% | 0.0427 | 0 / 0 | 1966 / 0 / 1965 | 170.66 |
| Two models | Demand new | 44.50 | 127.33 | 173.63 | 27.65% | 14.07% | 0.0428 | 0 / 0 | 2070 / 0 / 2070 | 179.69 |
| Balanced reload | Simple | 17.24 | 265.28 | 572.36 | 46.75% | 19.82% | 0.2589 | 272 / 0 | 5080 / 0 / 5069 | 70.56 |
| Balanced reload | Demand reference | 10.96 | 400.95 | 1348.33 | 49.46% | 19.51% | 0.2635 | 317 / 45 | 4791 / 0 / 4779 | 66.54 |
| Balanced reload | Immediate deletes | 24.83 | 201.83 | 729.81 | 42.98% | 18.18% | 0.2632 | 278 / 6 | 5516 / 0 / 5504 | 76.61 |
| Balanced reload | Demand new | 20.26 | 251.00 | 731.96 | 45.46% | 18.59% | 0.2635 | 272 / 0 | 5275 / 0 / 5263 | 73.26 |
| Scarce reload | Simple | 0.64 | 153.83 | 368.34 | 55.29% | 12.00% | 0.2279 | 332 / 0 | 4783 / 0 / 4770 | 78.15 |
| Scarce reload | Demand reference | 0.44 | 165.41 | 1521.85 | 70.03% | 8.73% | 0.2321 | 371 / 39 | 3216 / 0 / 3204 | 52.55 |
| Scarce reload | Immediate deletes | 0.48 | 132.44 | 681.30 | 62.97% | 9.50% | 0.2325 | 332 / 0 | 3989 / 0 / 3976 | 65.18 |
| Scarce reload | Demand new | 0.48 | 135.23 | 486.44 | 63.16% | 9.29% | 0.2322 | 332 / 0 | 3937 / 0 / 3925 | 64.33 |
| With sleep | Simple | 0.49 | 54.22 | 154.59 | 80.63% | 2.69% | 0.2702 | 264 / 0 | 12 / 13418 / 0 | 186.53 |
| With sleep | Demand reference | 0.49 | 69.28 | 277.89 | 82.42% | 3.63% | 0.2717 | 264 / 0 | 69 / 13282 / 0 | 185.43 |
| With sleep | Demand new | 0.50 | 32.33 | 118.91 | 86.70% | 1.66% | 0.2713 | 264 / 0 | 77 / 15340 / 0 | 214.12 |

* Compared with reference Demand, new Demand reduced p95 in every seed
  of all four groups. With two models p99 improved in 22/24. Increasing
  delete time from 0.304 to 3 s for model A, with the same factor for B,
  gave p95 of 150.7 / 154.6 / 137.6 s for Simple / reference / new.
  All requests completed in this sensitivity run.
* With full reload the two-worker results have a real cost. New Demand
  lost ten-second successes against reference Demand on all 24 seeds,
  and used more loads. Compared with immediate deletes it saved 241
  additions on balanced traffic and 52 on scarce traffic. The balanced
  p95 increased from 201.83 to 251.00 s. No throughput gain is established.
* On the independent sleep-enabled set new Demand also beat Simple at
  pooled p99. The [larger sleep-enabled sample](PLACEMENT_REPLAY.md)
  had a worse p99 than Simple. The ranking depends on the workload.

For a paired comparison we also allowed sleep on exactly the reload
schedules (same jobs, lengths and awake starts). On seeds 378–389
new Demand reached 86.40% within ten seconds instead of 45.46% with
full reload. Its p95 was 35.6 s. Its p99 was 746.0 s, worse than
reference Demand at 566.4 s and Simple at 201.8 s. The two-device
model accounted for 663 scheduler waits over ten minutes, compared
with 578 for reference Demand and none for Simple. On the scarce
schedule (366–377) with sleep, the corresponding counts were 261, 373
and 5. New Demand achieved 92.33% within ten seconds and 389.4 s p99.

A separate instrumented pass on development seeds confirmed that 306
of 749 proposed second deletes proceeded on scarce traffic (300–311)
and 204 of 1,009 on balanced traffic (264–275). Each had a confirmed
release. On the smaller workload (276–299) none of 47 second-delete
proposals went through. Normal passes can reconsider the same target.

### Can slow models starve?

M1 requires both GPUs on the same worker. In each scarce run it accounts
for 3,600 requests. Every other model received 14,400. Queue time includes
the full wait until a lease or timeout. TTFT percentiles include successful
responses. Failed includes timeouts. Some requests time out after the
first content token. The 332 M5 failures exhausted their context.

| Scarce reload | Model | ≤10 s | TTFT p95 / p99 s | Queue p99 / max s | Queue >600 s | Failed / timeout / no content | Adds per 1,000 |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Simple | M1 | 5.89% | 549.0 / 843.8 | 842.4 / 1201.4 | 141 | 0 / 0 / 0 | 192.5 |
| Simple | M2 | 49.33% | 123.5 / 163.4 | 163.0 / 230.2 | 0 | 0 / 0 / 0 | 82.2 |
| Simple | M3 | 46.99% | 122.1 / 160.4 | 160.0 / 288.2 | 0 | 0 / 0 / 0 | 90.5 |
| Simple | M4 | 55.85% | 106.1 / 139.1 | 138.8 / 203.4 | 0 | 0 / 0 / 0 | 98.5 |
| Simple | M5 | 81.35% | 142.6 / 329.5 | 319.0 / 796.9 | 24 | 332 / 0 / 0 | 12.8 |
| Demand reference | M1 | 1.81% | 2477.6 / 3315.8 | 3600.0 / 3600.0 | 1770 | 39 / 39 / 37 | 73.1 |
| Demand reference | M2 | 68.15% | 94.8 / 141.3 | 140.9 / 252.3 | 0 | 0 / 0 / 0 | 57.6 |
| Demand reference | M3 | 66.83% | 94.7 / 147.7 | 147.2 / 225.2 | 0 | 0 / 0 / 0 | 61.9 |
| Demand reference | M4 | 72.11% | 86.1 / 130.3 | 130.0 / 210.1 | 0 | 0 / 0 / 0 | 66.7 |
| Demand reference | M5 | 90.07% | 36.8 / 100.6 | 91.3 / 271.0 | 0 | 332 / 0 / 0 | 18.8 |
| Immediate deletes | M1 | 3.78% | 1679.8 / 2835.0 | 2833.8 / 3556.0 | 692 | 0 / 0 / 0 | 151.9 |
| Demand new | M1 | 3.64% | 1324.8 / 2358.9 | 2357.6 / 3219.6 | 454 | 0 / 0 / 0 | 136.7 |
| Demand new | M2 | 57.52% | 111.7 / 151.3 | 151.0 / 254.3 | 0 | 0 / 0 / 0 | 67.4 |
| Demand new | M3 | 58.04% | 107.7 / 144.6 | 143.9 / 213.9 | 0 | 0 / 0 / 0 | 73.3 |
| Demand new | M4 | 63.01% | 95.0 / 123.0 | 122.7 / 209.9 | 0 | 0 / 0 / 0 | 80.1 |
| Demand new | M5 | 88.94% | 42.2 / 100.4 | 90.9 / 187.7 | 0 | 332 / 0 / 0 | 18.5 |

The new rule reduced waits over 600 s on M1 from 1,770 to 454 and
eliminated the 39 observed timeouts. Simple had only 141 such waits.
New Demand still left a request waiting almost 54 minutes. Frequent
models M2–M4 lost ten-second successes against reference Demand.
With balanced reload M1 had 799 waits over 600 s for new Demand, compared
with 2,120 for reference Demand and 553 for Simple. The M1 maximum was
2,868 s and reference Demand recorded 45 timeouts. **No hard starvation
bound follows from zero timeouts in the final runs.**

### Prediction errors on each scheduler's own routes

Bias is prediction minus observed time until first content. A pair
requires a positive forecast and a token, even if a later error interrupts
the response. These samples include different queue states and routes.

| Workload | Policy | Pairs | Bias s | MAE s | p95 absolute s |
| --- | --- | ---: | ---: | ---: | ---: |
| Two models | Simple | 11487 | +6.17 | 29.19 | 96.58 |
| Two models | Demand reference | 11481 | +5.42 | 29.95 | 101.21 |
| Two models | Demand new | 11483 | +8.89 | 27.67 | 94.23 |
| Balanced reload | Simple | 71948 | +14.91 | 58.29 | 236.34 |
| Balanced reload | Demand reference | 71897 | -15.01 | 69.53 | 306.05 |
| Balanced reload | Demand new | 71948 | -1.30 | 51.57 | 194.94 |
| Scarce reload | Simple | 61148 | +13.92 | 39.46 | 125.02 |
| Scarce reload | Demand reference | 61108 | -32.29 | 51.11 | 122.96 |
| Scarce reload | Demand new | 61149 | -7.01 | 30.30 | 103.41 |
| With sleep | Simple | 71956 | +1.92 | 11.83 | 48.64 |
| With sleep | Demand reference | 71940 | -7.59 | 13.14 | 53.15 |
| With sleep | Demand new | 71953 | -2.65 | 7.07 | 26.50 |

## Reproduce

From the repository root, build `$out/final.test` with the overlay for
`2035a47a7` as shown in the [scheduler replay](SCHEDULER_REPLAY.md#reproduce).
The overlay changes application code only, keeping the new test harness.
Build `$out/new.test` from the current checkout. The smaller experiment needs
no paper data, endpoints, GPU or model downloads. Use an empty results
directory. Each scheduler invocation consumes one policy and one seed.

```bash
set -euo pipefail
export GOMAXPROCS=1
(cd logos-orchestrator/go && go test -mod=readonly -c -o "$out/new.test" ./worker)
run_switches() {
  local name=$1 begin=$2 end=$3
  shift 3
  local version input dir i
  local seeds=()
  for ((i=begin; i<=end; i++)); do
    seeds+=(--seed "$i")
  done
  for version in final new; do
    dir="$out/$name/$version"
    python3 -m benchmarks.residency_simulation.switch_replay --out "$dir" "${seeds[@]}" "$@"
    for input in "$dir"/*.in.json; do
      if [[ $version == new && $input == *-simple.in.json ]]; then
        continue
      fi
      LOGOS_REPLAY_PATH="${input%.in.json}" "$out/$version.test" \
        -test.run='^TestPaperReplay$' -test.v > "${input%.in.json}.log" 2>&1
    done
  done
  python3 -m benchmarks.residency_simulation.scheduler_summary \
    --variant "ref=demand:$out/$name/final" --variant "Simple=simple:$out/$name/final" \
    --variant "new=demand:$out/$name/new" --out "$out/$name/compare.json"
}
run_switches two 402 425 --load 25.85 --unload 0.304
run_switches slower 402 425 --load 25.85 --unload 3
# The following commands require the extracted paper library.
run_switches full 378 389 --package "$PACKAGE" --unload 3
run_switches rare 366 377 --package "$PACKAGE" --unload 3 --rare
run_switches warm 390 401 --package "$PACKAGE" --standby
run_switches balance 378 389 --package "$PACKAGE" --standby
run_switches standby 366 377 --package "$PACKAGE" --standby --rare
```

All policy arms within a scenario have matching hashes after removing
the policy name. When comparing full reload against sleep, match the
offered jobs and *awake* initial placements separately. Standby and
service costs intentionally differ. Times are virtual seconds from the
scheduling decision to the first simulated content token. All comparisons
use the [placement metrics](PLACEMENT_REPLAY.md#independent-simulated-validation).
The JSON contains each model's queue, token and completion metrics,
including the maximum wait and per-command rates per 1,000 submissions.
The immediate-delete development variant is a separate diagnostic.
It predates the checks that limit additional stops to overdue requests
and previously selected copies. It is not a runtime option.
