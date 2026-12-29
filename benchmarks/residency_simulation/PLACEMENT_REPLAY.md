# Demand scheduling under memory pressure

## What changed

The reference is [2035a47a7](https://github.com/LogosOSS/Logos/commit/2035a47a7fd26716c6c076d9439ffe88b95fec75).
It already has both [forecast corrections](SCHEDULER_REPLAY.md) and
the Demand default. The new build changes when a queued placement
can make progress.

* When a serving lane goes from busy to idle, notify its Demand planner
  if a compatible live request is waiting. The coalesced notification
  leaves the demand score alone.
* After a successful release and worker status confirmation, reconsider
  the waiting target. If it fits, dispatch through the normal queue.
  A second release requires evidence that memory was freed. A further
  full unload has an additional [waiting-time check](SWITCH_REPLAY.md).
  Do not escalate directly from sleep to deletion of the same lane.
* With cross-provider deduplication enabled, fresh bookings can temporarily
  exhaust admission on a fitting peer. Wait up to one planning cycle for
  a new report when the engine has no backlog and the booking limit has
  room. Recheck each request's provider set and context size. Benchmark
  reservations are exempt.
* A warm estimate of zero can use the engine's cumulative median TTFT
  if available. A positive estimate is left intact. The replay learns
  from individual completions and omits that histogram. The separate
  warm hardware experiment exercises this fallback.

### Selection

Development used seeds 42–44 and 57–62. Triggering a fresh global pass
instead of continuing the pending placement improved p95 but showed
inconsistent p99. Suppressing all additional copies hurt individual
models. Age alone was a poor indicator of whether the current generation
could finish soon. Testing the two notifications together gave these
illustrative results before the last telemetry and context safeguards.
Each row received the same 54,000 arrivals.

| Variant | p95 s | p99 s | ≤10 s | Activations per 6,000 arrivals |
| --- | ---: | ---: | ---: | ---: |
| Continuation only | 49.1 | 738 | 83.66% | 1,086 |
| Delay idle notification by 5 s | 49.4 | 1,047 | 84.78% | 1,121 |
| Both notifications and admission check | 40.1 | 483 | 85.54% | 1,160 |

Additional comparisons on seeds 87–164 informed selection. The admission
check improved the ten-second share in all six workload groups. Its p95
impact was mixed. For example, on long generations (117–128) it increased
p95 from 65.2 to 71.9 s. The following validation uses different seeds.

## Independent simulated validation

These runs measured the sleep-enabled candidate before the subsequent
full-unload and dispatch checks. No delete commands completed in any of
these groups. For additional runs of the final code on fresh seeds, see
the [model-switch study](SWITCH_REPLAY.md#held-out-results).

The workload generator, GPU service model and [limitations](SCHEDULER_REPLAY.md#design)
are unchanged. Each seed has 1,500 requests per arrival pattern, the same
two workers and a rotating archived initial placement. Observed draws use
the empirical length library. The serialized-prefill and long-decode
experiments stress two separate service assumptions. Seeds 165–206 were
reserved for this comparison. Each arm ran independently. Offered traces
including lengths and initial placements are checked by SHA-256 after
removing the policy name. Asynchronous events and tie breaks can vary.

Times start at scheduling and end on first simulated content, including
the scheduler queue. Percentiles pool successful streams across each
group, using linear interpolation. Both threshold columns count every
arrival. Slow includes all failures and successes taking over 100 s.
RPS divides completions by elapsed virtual time including drain, summed
over schedules. Timeouts are a subset of failures. Activations count
add and wake commands. A model's ten-second share uses its own arrivals.

| Workload | Policy | p50 s | p95 s | p99 s | ≤10 s | Slow | Worst model ≤10 s | RPS | Failed / timeout | Activations |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Observed, 144,000 | Simple | 0.495 | 64.7 | 191 | 79.79% | 3.35% | 35.50% | 0.2612 | 660 / 0 | 26,446 |
| | Demand reference | 0.486 | 79.9 | 604 | 81.67% | 4.42% | 35.40% | 0.2629 | 660 / 0 | 26,098 |
| | Demand new | 0.496 | 40.9 | 491 | 85.46% | 2.61% | 50.74% | 0.2629 | 660 / 0 | 29,745 |
| Serialized, 36,000 | Simple | 0.744 | 130.5 | 818 | 74.97% | 6.64% | 30.38% | 0.2637 | 184 / 0 | 6,456 |
| | Demand reference | 0.596 | 388.8 | 1,751 | 77.33% | 8.53% | 23.17% | 0.2677 | 184 / 0 | 6,328 |
| | Demand new | 0.638 | 102.2 | 1,210 | 82.54% | 5.54% | 38.79% | 0.2671 | 184 / 0 | 7,387 |
| Long, 72,000 | Simple | 0.462 | 482.3 | 2,072 | 78.43% | 9.11% | 24.00% | 0.2415 | 369 / 5 | 9,204 |
| | Demand reference | 0.462 | 318.5 | 1,904 | 79.89% | 8.21% | 27.36% | 0.2430 | 366 / 2 | 9,819 |
| | Demand new | 0.472 | 193.3 | 1,787 | 83.10% | 6.50% | 42.03% | 0.2433 | 364 / 2 | 11,644 |

**Trade-offs.** The new build improved the ten-second share in 42/42
paired seeds against Demand, p95 in 37/42 and p99 in 38/42. The p50 was
lower in only 6/42. There is no consistent throughput gain.
On observed traffic, p95 across seeds had an interquartile range
of 30.6–50.8 s, versus 57.6–126.2 s for the reference and 54.8–75.8 s
for Simple. A second Simple run on the new binary yielded 79.65% within
ten seconds, p95 64.1 s and p99 192 s.

Across the four observed patterns p95 improved relative to both references.
Mixed p99 rose from 661 to 930 s compared with Demand. Simple had the
lowest observed p99 in **each** pattern. The new policy issued 14.0%
more activation commands than Demand. Of 29,745, 29,590 were wakes and
155 were adds. It also issued 29,760 sleeps and no deletions. The service
model assigns a cost to each switch. Hardware costs can differ.

For context, running the original paper schedules on seeds 42–44 three
times (18,000 arrivals per run) gave these medians of pooled percentiles.
These are **simulations**. The [historical reproduction](PAPER_REPLAY.md)
reversed the original hardware throughput ranking.

| Policy | p95 s | p99 s | ≤10 s | RPS | Failed / timeout |
| --- | ---: | ---: | ---: | ---: | ---: |
| Simple | 267.9 | 2,053 | 77.53% | 0.2464 | 146 / 50 |
| Demand reference | 309.3 | 1,745 | 79.45% | 0.2489 | 96 / 0 |
| Demand new | 82.1 | 1,203 | 82.78% | 0.2480 | 96 / 0 |

### Forecast errors on independently scheduled routes

A pair requires a positive prediction for the decision-time route and
a measured first token, including interrupted streams. Bias is prediction
minus measurement. Routing changes affect this comparison. For an
identical-state comparison of the earlier formulas, see the
[paired experiment](SCHEDULER_REPLAY.md).

| Observed | Pairs / 144,000 | Bias s | MAE s | p95 absolute error s |
| --- | ---: | ---: | ---: | ---: |
| Simple | 143,895 | +9.16 | 20.43 | 56.83 |
| Demand reference | 143,870 | −9.92 | 17.05 | 61.67 |
| Demand new | 143,905 | −8.16 | 13.82 | 32.88 |

Long decodes still cause large underestimates. On that workload the new
build had −38.29 s bias, 50.62 s MAE and 134.47 s p95 absolute error
across 71,951 pairs.

### Activation audit

A separately instrumented run tracked grants after each add or wake, up to
the next sleep, removal or end of the run. With 54,000 arrivals per arm on
the development seeds, 178/8,714 reference activations and 197/10,419 new
activations served no request. The additional activations mainly served
waiting traffic. Even a useful activation has a cost. A separate event
trace recorded 17,238 idle notifications, 10,107 continuation checks and
1,687 immediate further releases. The fresh-booking condition matched
7,710 distinct waiters. All eventually obtained a lease. A positive check
does not by itself establish an avoided switch. Instrumentation affects
interleavings, so these counts belong to their own runs.

## Real hardware

These are separate, small, non-production experiments. All prompts were
synthetic. Requests specified a single local deployment. All inference stayed on local workers. No application deployment or policy override was retained.

### Warm admission

A test adapter ran the Go registry before each actual request, took an
estimate at admission, called `AcquireQueued`, held the lease through the
stream and fed back live engine counters. It forwarded the selected local
deployment to the installed orchestrator. TTFT runs from the outer queue
start to the first non-empty `delta.content` through the local HTTP stream.
A successful stream also required completion and a final marker. Each
policy issued the same requests. We rotated the order to spread cache
effects. The single warm lane gave the adapter no choice of worker or
residency action. This tests live inference and admission timing only.

| System | Variant | Completed | p50 / p95 / p99 s | ≤10 s | RPS | Positive predictions |
| --- | --- | ---: | --- | ---: | ---: | ---: |
| NVIDIA | Simple | 120/120 | 0.146 / 0.606 / 0.855 | 100% | 0.988 | 0 |
| | Demand reference | 120/120 | 0.149 / 0.674 / 0.866 | 100% | 0.990 | 0 |
| | Demand candidate | 120/120 | 0.148 / 0.592 / 0.852 | 100% | 0.992 | 120 |
| Apple Silicon | Simple | 18/18 | 1.396 / 5.741 / 7.796 | 100% | 0.312 | 2 |
| | Demand reference | 18/18 | 1.493 / 7.432 / 8.376 | 100% | 0.315 | 0 |
| | Demand candidate | 18/18 | 1.835 / 6.499 / 7.819 | 100% | 0.317 | 0 |

The NVIDIA run used the installed transport at `f084b85b2`, a 0.5B model,
six orders of 20 requests per arm, 116–3,124 input tokens and 32–192
output-token limits. The engine reported TTFT but lacked the separate
prefill and decode measurements. Freezing the same initial histogram for
all arms allowed the candidate to estimate all 120 admissions. Bias was
−28 ms, MAE 85 ms and p95 absolute error 424 ms. Missing predictions
cannot be counted as zero error. A 48-request calibration run and a
100-request pilot stopped by the idle check are excluded.

The Apple run used `a6dc45a79` for inference after a scoped temporary
loader started one calibrated 7B four-bit model. Only one of the three
online workers advertised it. The shared 27B model exceeded memory
headroom. The adapter rotated three orders of six requests per policy,
116–436 input tokens and 32–64 output-token limits. No usable histogram
was present at the start. Only two requests had measurable queue estimates.
With 18 observations, p99 is close to the maximum. These samples do not
measure multi-worker routing or show a consistent warm-latency improvement.

### Two-model GPU experiment

An isolated full Go orchestrator ran the selected policy in front of one
16 GB NVIDIA GPU. Two calibrated instruction models each occupied roughly
13 GB while active and retained a smaller allocation while sleeping. The
test used a local cache with network downloads disabled, refused automatic
deletions or new loads, and pinned each request to the same worker. None
of those refusals fired during the measured switches. Unlike the warm runs,
the tested planner actually chose when to release memory and wake a lane.

Start with the 0.5B model awake and the 14B model asleep. Submit one
stream, then a request for the other model while the first is running.
Reverse direction after the first pair and allow both streams to finish.
Count a switch only after telemetry confirms the release. In addition
to parsing streamed content, record the prediction at admission and
the internal duration from `queueStart` to `outcome.first`, excluding
the transport to the HTTP caller. Restart the test orchestrator for each
policy. Engine caches and learned latency observations can persist.

The first complete pilot used 320 synthetic words with output limits of
1,600 and 384 tokens respectively for the active streams, then 256 words
and a 64-token limit for the waiting requests one second later. The same
four inputs ran per variant. Both directions triggered the new notification
and targeted continuation. The candidate here preceded the final
multi-lane and context-size safeguards.

| Waiting request, internal TTFT | Simple | Demand reference | Demand candidate |
| --- | ---: | ---: | ---: |
| Switch to 14B | 11.78 s | 11.77 s | 6.99 s |
| Switch back to 0.5B | 33.25 s | 33.43 s | 38.85 s |

The direction of the effect reversed. A further partial pilot with two
waiters was excluded from comparisons when an activity check stopped the
run. The original process, lane configuration and awake state were
restored. No multi-worker speedup follows from one GPU.

For repeat measurements, rotate the three policy orders with each arm in
each position once. Vary active-stream inputs over 80, 400 and 1,024 words,
the small model's token limits over 512, 1,024 and 1,600, and the large
model's over 144, 256 and 384. Offer one, two or three requests for the
sleeping model beginning 0.7 s after the stream starts, spaced by 0.15 s.
Keep the same inputs, limits, start states and arrival offsets across
variants. Count failed requests against the ten-second target and verify
the policy and actual command counters for each run.

The completed run used four independent senders. Actual start offsets
matched the schedule to within 1 ms. The longest-input group ran first
(new, Simple, reference), then the medium group (Simple, reference,
new), then the short group (reference, new, Simple). All three arms
generated 3,981 tokens each with matching input lengths. Two earlier
partial trials stopped on activity or readiness checks and are excluded.
The measured candidate included the live scheduling changes. The later
full-unload safeguards do not apply to this sleep-only experiment.

| Policy | Successful | p50 / p95 / p99 s | ≤10 s | Waiting p50 / p95 s | RPS | Prediction pairs | Bias / MAE / p95 absolute s |
| --- | ---: | --- | ---: | --- | ---: | ---: | --- |
| Simple | 18/18 | 22.09 / 63.99 / 64.09 | 6 | 33.49 / 64.03 | 0.074 | 15 | −17.42 / 19.33 / 57.51 |
| Demand reference | 18/18 | 20.50 / 33.96 / 34.02 | 6 | 32.08 / 33.99 | 0.099 | 15 | −11.33 / 14.47 / 27.54 |
| Demand new | 18/18 | 13.68 / 24.30 / 24.41 | 9 | 23.40 / 24.35 | 0.140 | 18 | −4.82 / 8.96 / 17.79 |

Each arm had six active streams and twelve waiting requests. All six
switches per arm had confirmed releases and six wakes. New Demand logged
six idle notifications, six rechecks and six targeted dispatch calls.
Across the same twelve waiting requests, absolute error averaged 23.69,
17.59 and 12.96 s. RPS uses the sum of active HTTP windows, excluding
setup and deliberate pauses. In the medium group the active reverse
stream lasted 38.71 s on Simple and about 14 s on both Demand builds,
despite identical output lengths. This contributes to Simple's tail and
throughput deficit. The sample is too small for stable tail estimates.
The original orchestrator, awake model and lane configuration were
verified after removing the temporary model.

## Reproduce the simulations

Use the package and build steps in [the earlier comparison](SCHEDULER_REPLAY.md#reproduce)
through the creation of `final.test`. That binary is the reference.
Use a fresh output directory and keep the individual log files for the
activation counters. Repeat the control command in separate directories
for the three control replicates.

```bash
set -euo pipefail
export GOMAXPROCS=1
(cd logos-orchestrator/go && go test -mod=readonly -c -o "$out/new.test" ./worker)
run_group() {
  local group=$1 first=$2 last=$3
  shift 3
  local version input dir seed
  local seeds=()
  for ((seed=first; seed<=last; seed++)); do
    seeds+=(--seed "$seed")
  done
  for version in final new; do
    dir="$out/$group/$version"
    python3 -m benchmarks.residency_simulation.current_replay --package "$PACKAGE" \
      --out "$dir" --prepare --start simple "${seeds[@]}" "$@"
    for input in "$dir"/*.in.json; do
      LOGOS_REPLAY_PATH="${input%.in.json}" "$out/$version.test" \
        -test.run='^TestPaperReplay$' -test.v > "${input%.in.json}.log" 2>&1
    done
  done
  python3 -m benchmarks.residency_simulation.scheduler_summary \
    --variant "Demand=demand:$out/$group/final" --variant "Simple=simple:$out/$group/final" \
    --variant "New=demand:$out/$group/new" --variant "SimpleCheck=simple:$out/$group/new" \
    --out "$out/$group/compare.json"
}
run_group observed 165 188 --workload observed
run_group serial 189 194 --workload observed --serial-prefill
run_group long 195 206 --workload long
run_group control 42 44 --workload control
```

The JSON includes per-seed, per-model and per-pattern results, prediction
coverage and input digests. The replay needs no live endpoints. Hardware
numbers require equivalent model availability, configuration, warm state,
live telemetry and local serving capacity. The hardware transport and
instrumented lab builds are outside the replay.
