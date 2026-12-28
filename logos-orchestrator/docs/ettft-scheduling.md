# ETTFT-Corrected Classification Scheduling (ECCS)

## 1. Problem Statement

Multi-model inference on VRAM-constrained hardware creates a fundamental tension: **classification accuracy** (choosing the right model for the task) and **infrastructure responsiveness** (choosing a model that can serve the request quickly) are competing objectives.

A classification layer scores models by task suitability — policy compliance, token budget matching, pedagogical ranking. But it is **infrastructure-blind**: it cannot know whether the top-ranked model is loaded in GPU memory (0s latency), sleeping with weights retained (2.5s wake), or entirely cold (45s load from disk requiring VRAM eviction).

The naive approach — always serving the classification winner — degrades into pathological behavior under VRAM contention. When 3 models compete for 2 GPU slots, the classifier's top choice is cold ~33% of the time, producing 45-second delays even when an equally-suitable model is already warm.

## 2. Core Insight

Classification scores are **task-optimal but deployment-unaware**. Infrastructure state introduces a **cost-to-serve** dimension that the classifier cannot observe. The key insight is that this cost can be expressed as a **range-scaled additive penalty** in the same unit space as classification weights, enabling principled score correction without destroying the classifier's rankings for models in the same infrastructure state.

## 3. Formal Definition

### Corrected Score

```
corrected(m, p) = w(m) - penalty(m, p)
```

where `w(m)` is the classification weight for model `m` and `penalty(m, p)` accounts for the expected wait on provider `p`.

### Range-Scaled Additive Penalty

```
penalty = min(E[wait] / H, 1.0) × S × α
```

| Symbol | Name | Value | Description |
|--------|------|-------|-------------|
| `E[wait]` | Expected wait | varies | Infrastructure overhead + queue wait (seconds) |
| `H` | Normalization horizon | 60s | Maximum expected wait before penalty saturates |
| `S` | Weight span | computed | Dynamic range of candidate classification weights |
| `α` | Correction strength | 1.5 | Penalty multiplier (allows infrastructure to override classification when cost is extreme) |

### Weight Span

The span adapts the penalty magnitude to the current candidate set:

```
S = max(w_max - w_min, max(|w_max|, |w_min|) × 0.2, 1.0)
```

This handles:
- **Normal case**: span = classification score range (penalty proportional to how much the classifier cares about ordering)
- **Close weights**: 20% floor prevents vanishing corrections when candidates are similarly ranked
- **Negative weights**: classification rebalances around median of 0, so weights can be negative. Additive penalty correctly subtracts from both positive and negative scores.
- **Single candidate**: floor of 1.0 ensures non-trivial penalty even with one option

### Expected Wait Decomposition

```
E[wait] = state_overhead + reclaim + queue_wait + decode_step + prompt_tokens × prefill_per_token
queue_wait = (scheduler_depth + engine_waiting + overflow) × generation_time / effective_parallel
```

For queue-wait estimation, each loaded/running lane contributes `max(1, num_parallel, requests_running)` to `effective_parallel`. The full-context guarantee supplies a baseline; a higher observed running count shows that short requests already execute concurrently and must not be counted as backlog. `active_requests` includes accepted work that the engine has not started and never raises this divisor. Missing signals fall back to one per ready lane; without a ready lane the estimate uses one. This is a conservative service estimate, not a guaranteed maximum throughput or an admission limit. Sleeping and starting lanes do not add service concurrency before they are ready; the existing state overhead still accounts for waking or loading. The loose in-flight ledger ceiling and stored `providers.parallel_capacity` never enter this queue-wait divisor.

For ready lanes, count the greater of reported active work plus fresh reservations and all outstanding leases on each lane. Fresh means booked since the last worker report. Earlier bookings can already be included in that report. Subtract the engine waiting count from the accepted total before computing overflow, with reported running work as the lower bound. Only work above effective parallelism counts as overflow. The next report clears the fresh count.

For example, a lane guaranteeing one full-context sequence can have eight short sequences running, no waiting requests and no extra bookings. It has zero queue contribution. With four additional requests waiting in the engine, eight concurrent sequences and a 12 s service time, its queue contribution is 6 s. The separate cost to drain this lane for another model still includes running work.

If a warm estimate is zero, use the lowest valid median of the engine TTFT
histograms from eligible lanes, excluding known context windows shorter
than the prompt. Some engines report time to first token
without separate prefill and decode measurements. This fallback already
includes engine waiting, so it only replaces a missing estimate. An empty
histogram, inconsistent counts or a median in the open-ended bucket cannot
supply a prediction. A process-wide median cannot distinguish prompt lengths
or account for transport to the client.

Demand also responds to worker status changes. When a busy lane becomes
idle, the worker can recheck compatible queued requests immediately. After
confirmed reclamation, it rechecks the waiting target and current capacity
before placing it or releasing another lane. A sleep report alone cannot
trigger immediate deletion of that same lane. These events leave request
counts and the configured scheduling policy unchanged.

With the competitive eviction gate enabled, an idle lane without sleep
support can otherwise block a multi-device model indefinitely. For a live,
eligible request, compare time already spent waiting to twice the larger
of the configured cold tenure and the sum of both model startup times.
Use prior observed startup times, then calibration, then the existing
45-second fallback. Once this budget is exhausted the resident score
alone no longer vetoes a full unload. The competitive ratio, queue,
tenure, lock and capacity checks still apply. An immediate second full
unload also requires that the original plan already needed that idle
copy and that the wait still qualifies at dispatch. After that second
stop, a fitting request can start immediately. Any further release
needs a normal planning pass because memory reports can lag behind
the lane inventory. There is no hard upper bound on waiting.

With cross-provider deduplication enabled, Demand can defer a second
placement while fresh bookings have used up a fitting lane's allowance
since its last report. This only applies when the engine reports no
waiting work and the booking limit has room. A new status clears fresh
bookings. After one planning cycle this check no longer defers placement.
Benchmark reservations retain their normal placement rules.

Demand also considers the cost of occupying another worker. A single-GPU
stream already running for more than a planning cycle can prevent an
additional copy on a worker that supports a calibrated multi-GPU model.
This requires cross-provider deduplication and either a waiting request for
the wider model or real demand within its cold-start interval. For queued
work the original lane must be eligible for that request. The delay ends
when the lease ends, eligibility changes, or the wait reaches the lease's
age at arrival. A deadline also limits this delay to half the available
time and reserves startup time plus a planning cycle. An explicit request
for only the other worker can still place there.

When a worker already serves a single-GPU model, Demand can wake a
second copy sleeping on the same worker. With deduplication and recent
demand for a calibrated multi-GPU model, that speculative wake needs
the same pressure as a remote standby unless the single-GPU model has
a registry waiter. Across eligible workers, sum the larger of bookings
or reported running plus waiting requests on each lane of the model.
A total of four qualifies. The first copy keeps its existing rules.
This reduces [unused wakes](../../benchmarks/residency_simulation/STANDBY_REPLAY.md)
but can delay a second copy during long streams.

With the competitive eviction gate and the default wake ratio, a queued
multi-GPU wake may use a smaller margin after four planning cycles or
twice the cold waiter tenure, whichever is longer (40 seconds by default).
Demand must still strictly exceed the combined scores of all necessary
victims. Each release must be an idle sleep. An explicit
`LOGOS_WAKE_COMPETITIVE_RATIO`, a busy drain or any full unload keeps
the usual threshold.

See the [paired estimator replay](../../benchmarks/residency_simulation/SCHEDULER_REPLAY.md),
[placement experiments](../../benchmarks/residency_simulation/PLACEMENT_REPLAY.md),
[model changes without sleep](../../benchmarks/residency_simulation/SWITCH_REPLAY.md)
and [multi-GPU contention results](../../benchmarks/residency_simulation/WIDE_DEMAND.md)
for measurements and limitations.

## 4. Infrastructure Tiers

The estimator maps runtime state + VRAM availability into six tiers:

| Tier | Overhead (s) | Condition | Description |
|------|-------------|-----------|-------------|
| **WARM** | 0.0 | Lane loaded/running | Serve immediately |
| **SLEEPING** | 2.5 | Lane sleeping, KV cache fits in available VRAM | Wake from L1 sleep (weights on GPU, allocate KV cache) |
| **SLEEPING_RECLAIM** | 2.5 + reclaim | Lane sleeping, KV cache > available VRAM | Must evict another model's KV cache first, then wake |
| **COLD** | 45.0 | Lane cold/starting, model fits in available VRAM | Cold load from disk |
| **COLD_RECLAIM** | 45 + reclaim | Lane cold, model > available VRAM | Must evict another model to free VRAM, then cold load |
| **UNAVAILABLE** | ∞ | No lanes / all stopped/error | Cannot serve; logosnode models queue as COLD fallback |

The table gives fallback costs. A learned load or wake time replaces its fallback.
Reclaim includes 3 seconds per necessary eviction plus time to drain the remaining batches.
A learned total for the combined tier supersedes both load and reclaim.

When a target already has waiting requests, a long-running lease on a lane required for placement
can delay the entire queue. For each such lane, use the age of its oldest outstanding lease if it
exceeds the reported median service time. Limit this estimate to the remaining time to decode
a full context at the observed time per output token. The true response length is unknown.
If there is no usable context or decode rate, retain the batch estimate.

These intervals overlap across lanes and can overlap the predicted backlog.
Take the largest of the lane estimates, cap it at the age of the oldest eligible target waiter,
and raise the sum of queue and reclaim to at least that value. A 40 s lease, a 25 s waiter
and 4 s of backlog give a 21 s reclaim estimate if the context allows it and the batch estimate
is lower. This calculation only affects the forecast. It cannot authorize an eviction or extend
the drain timeout.

## 5. Multi-Provider Expansion

The scheduler expands each `(model_id, weight)` across **all** matching deployments:

```
candidates × deployments → scored_candidates
```

For example, model X on logosnode (sleeping, E[wait]=2.5s) and Azure (warm, E[wait]=0.3s) produces two entries with the same classification weight but different penalties. Azure (0.3s) beats sleeping logosnode (2.5s) for the same model.

Key rules:
- **Cloud providers never queue**: accept (WARM/BUSY) or reject (UNAVAILABLE) immediately
- **Only logosnode deployments queue**: when no candidate can be served immediately, the request queues on the highest-scored logosnode candidate
- **Same model, two logosnode providers**: both are scored independently — a loaded provider-B beats cold provider-A

### Named-model peer ranking

When the candidate list contains **one distinct model ID** and ETTFT correction is enabled, the scheduler first orders that model’s deployments by time to first token (`expected_wait_s`). The full wait matters even above the 60-second correction horizon. A 61-second wait therefore ranks ahead of a 600-second wait. GPU performance weights break ties. Prefix affinity applies only to multi-model routing.

For non-streaming requests under an ETTFT-based residency policy, the scheduler estimates **time to completion** for the initial group of two or more ready local peers. A cloud, sleeping or cold deployment ends the group. Streaming, multipart and provider-pinned requests keep their usual routing.

The completion estimate uses the provider’s learned end-to-end latency for this model, falling back to the lowest observed median among its routable warm lanes. A peer with no measurements uses the median from the group, or the default generation time when every peer lacks history. End-to-end latency includes first-token time. Worker latency excludes time in the orchestrator queue, so the scheduler adds the estimated wait for that backlog. It also accounts for extra reservations since the worker report, scaling their cost by the greater of the ready replica count and reported concurrent requests. The current ETTFT sets a floor on the resulting estimate.

The scheduler tries the shortest completion forecasts first. Within 10% of the fastest forecast in each group, it prefers peers with an observed idle lane. Any outstanding reservation made since the report can occupy that lane, so the peer loses this preference until the reservation finishes or a fresh report confirms spare capacity. GPU performance weights break remaining ties. Each worker still checks admission. When completion ranking applies, the routing decision lists candidates in reservation order and includes `expected_finish_s`, `peer_has_idle_lane` and `peer_active_requests` for completion-ranked peers.

When two or more distinct model_ids are classified (RESOURCE multi-model selection), ranking keeps the corrected-score policy below, including the warm-lane prefix-affinity bonus. With `ettft_enabled=False`, both modes use pure classification weights.

## 6. Properties

### Same-State Ordering Invariant

Two models in the **same infrastructure state** receive **identical penalties** (because `E[wait]` depends only on state + queue, not on classification weight). This means:

```
state(A) = state(B) ⟹ corrected(A) > corrected(B) ⟺ w(A) > w(B)
```

The classifier's relative ordering is preserved within each infrastructure tier. ETTFT correction only reranks across tiers.

### Bounded Correction

The maximum penalty is `S × α = weight_span × 1.5`. This means:
- A cold model (45s) can be penalized by up to **112.5%** of the weight span (0.75 × 1.5 = 1.125×), enough to overcome most classification advantages
- A sleeping model (2.5s) is penalized by only **6.25%** of the span (0.042 × 1.5), barely noticeable but sufficient to break ties
- At the extreme, only models with wait ≥ 40s lose more than 100% of the weight span

### Ablation

Setting `ettft_enabled=False` disables correction entirely: `corrected = w(m)`. This provides a clean baseline for evaluating whether infrastructure-aware reranking improves system throughput.

## 7. Scientific Connections

### 7.1 Ski Rental Problem (Competitive Analysis)

The decision "should I pay 45s to cold-load model A, or use already-warm model B?" is a variant of the **ski rental problem** (Karlin et al., 1988). The rental cost is the classification quality delta; the purchase cost is the cold-load latency. Our competitive ratios in the capacity planner (1.5× wake, 2.0× load, 3.0× drain) are analogous to the deterministic 2-competitive algorithm for ski rental.

> Karlin, A. R., Manasse, M. S., Rudolph, L., & Sleator, D. D. (1988). Competitive snarky algorithms for paging in the dark. *ACM SIGACT News*, 19(2), 86-90.

### 7.2 Multi-Armed Bandit with Switching Costs

Model selection under state-dependent costs maps to the **multi-armed bandit problem with switching costs** (Agrawal et al., 1988). Each model is an arm; the reward is classification quality; pulling a different arm incurs a switching cost (model swap latency). The ETTFT correction acts as a state-dependent cost adjustment that biases toward the currently-loaded "arm," reducing unnecessary switching.

> Agrawal, R., Hedge, M. V., & Teneketzis, D. (1988). Asymptotically efficient adaptive allocation rules for the multiarmed bandit problem with switching cost. *IEEE Transactions on Automatic Control*, 33(10), 899-906.

### 7.3 Admission Control and Queueing Theory

The queue-capacity-normalized penalty (`queue_rounds = depth / parallel`) follows standard **admission control** formulations from queueing theory. The expected wait scales linearly with queue depth and inversely with service capacity, matching the M/M/c queue mean wait approximation. The generation time parameter acts as the service rate inverse.

> Kleinrock, L. (1975). *Queueing Systems, Volume I: Theory*. Wiley-Interscience.

### 7.4 Virtual Memory and Working Set Model

VRAM management in the capacity planner directly parallels Denning's **working set model** (1968) for virtual memory. GPU VRAM is physical memory; models are processes; loading/evicting models is page-in/page-out. The anti-thrash tenure (5s grace period) mirrors the working set window that prevents thrashing. The reclaim tiers (COLD_RECLAIM, SLEEPING_RECLAIM) correspond to page faults that require eviction.

> Denning, P. J. (1968). The working set model for program behavior. *Communications of the ACM*, 11(5), 323-333.

### 7.5 Cost-Aware Scheduling

The range-scaled penalty is a form of **cost-aware scheduling** where the "cost" is deployment latency. This approach appears in Hadoop YARN's capacity scheduler (Vavilapalli et al., 2013) and Kubernetes resource-aware scheduling, where placement decisions balance task affinity (analogous to classification weight) against resource availability (analogous to ETTFT).

> Vavilapalli, V. K., et al. (2013). Apache Hadoop YARN: Yet another resource negotiator. *Proceedings of the 4th annual Symposium on Cloud Computing*, 1-16.

### 7.6 Range-Scaled Utility Correction

The normalization by weight span is related to **range normalization** in multi-criteria decision making (MCDM). By expressing the penalty as a fraction of the classification score range, the correction magnitude adapts to the classifier's confidence distribution, avoiding both over-correction (when weights are tightly clustered) and under-correction (when weights are spread).

> Hwang, C. L., & Yoon, K. (1981). *Multiple Attribute Decision Making: Methods and Applications*. Springer-Verlag.

## 8. System Architecture

```
Request → Classification Layer → ECCS Scheduler → Provider
              ↓                       ↓
        w(m) weights          corrected(m,p) scores
                                     ↓
                              Multi-Provider Expansion
                              (model × deployment)
                                     ↓
                              ETTFT Estimation
                              (view + VRAM + queue)
                                     ↓
                              Immediate Select or Queue
                                     ↓
                              Capacity Planner
                              (wake/load/evict signals)
```

### Components

1. **ETTFT Estimator** (`ettft_estimator.py`): Pure-function module. Maps `ModelSchedulerView` + VRAM state → `EttftEstimate` with expected wait decomposition.

2. **Correcting Scheduler** (`correcting_scheduler.py`): Expands candidates across deployments, computes range-scaled scores, attempts immediate reservation, queues on logosnode if needed.

3. **Capacity Planner** (`capacity_planner.py`): Background loop managing VRAM ledger, sleep/wake lifecycle, demand-aware eviction. Receives `on_capacity_needed` signals from the scheduler to short-circuit the 30s planning cycle.

4. **Queue Manager** (`priority_queue.py`): Per-(model_id, provider_id) priority queues with starvation prevention (priority aging: LOW→NORMAL after 10s, NORMAL→HIGH after 30s).

## 9. Orchestrator-Level Admission Control

Scoring decides *where* a request should go; admission decides *whether it should leave the orchestrator at all*. The two are separate on purpose.

A request that has been forwarded to a worker is committed. It sits in the engine's own queue, where the orchestrator can no longer:

1. **hand it back** — a worker asked to drain for a restart must first finish everything already forwarded, so wait-mode takes longer the deeper the engine queue is;
2. **reorder it** — a high-priority request arriving later cannot jump ahead of what is already inside the engine;
3. **re-route it** — a peer worker that frees a slot first cannot take over;
4. **place it well** — the prefix-affinity decision below is fixed at forward time and cannot be revisited.

None of that is lost while the request waits in the orchestrator queue. So the orchestrator forwards only what a worker can *start*, and keeps the rest.

### Signals

Admission reads the live lane signals the worker reports (the same ones §4 uses for tier estimation):

**Nothing outside the engine can predict whether vLLM will start a given request or park it.** That depends on whether the new sequence's KV blocks fit against what the running sequences currently occupy — neither exposed nor derivable from the outside. The engine reports the answer only afterwards, as `num_requests_waiting`. Admission is therefore retrospective by necessity: forward while nothing is observed waiting, stop at the first observed waiter.

**What that buys, measured rather than assumed.** On logos-dev, 60 concurrent requests against a lane serving ~0.5 req/s:

| | engine backlog (avg) | peak | share of samples at zero |
|---|---|---|---|
| before this gate | 0.35 | 4 | — |
| with the gate | 0.53 | 5 | 71% |

The gate does **not** drive the engine-side queue to zero, and the earlier claim in this document that it holds it "at about one request" was wrong. The reason is structural: the step granted per worker report (`batch_limit`) is not tied to the rate at which the lane drains. At 4 per report and roughly one report per second, admission runs at ~4/s against a service rate of ~0.5/s, so whenever the signal reads clear — 71% of samples — the queue grows again until the next report shows it. Holding it near zero would need the engine's true admission capacity, which is exactly what vLLM does not expose.

What the gate does deliver is bounded exposure and gated decisions: a 60-wide burst is no longer committed wholesale (56 of 60 held), every dispatch consults the live signals, and the backlog stays small — peak 5 against 22 in flight.

| Signal | Source | Gate |
|--------|--------|------|
| `queue_waiting` | vLLM `num_requests_waiting` | The engine is already parking work → hold (`BACKEND_QUEUE_PRESSURE_THRESHOLD`, a constant — see §11) |
| forwarded since the last report | orchestrator-local | Step used up → hold as `awaiting_signal` until the worker reports back |
| `gpu_cache_usage_percent` | vLLM `gpu_cache_usage_perc` | Scales the next dispatch step by free KV fraction, with a minimum step of one; high cache use alone does not show saturation |

**`num_parallel` is deliberately not used as a ceiling.** It is the concurrency vLLM guarantees *at full context* — the "Maximum concurrency for N tokens per request" line from its startup log, which the lane-health panel shows as `(min. c)`. Real requests use a fraction of their context, so the engine runs far past it: a production lane serves 8 concurrent requests with `num_parallel = 1` at 78% KV. Read as a ceiling, that lane would be throttled eightfold. It is a *lower bound on capacity*, which makes it sound as a step size and wrong as a limit.

**The signals are sampled, so the gate also counts its own sends.** Every request arriving inside one sampling window reads the same `queue_waiting`, so a simultaneous burst passes untouched — measured on logos-dev, 60 concurrent requests produced zero holds before this, and 56 after. The orchestrator therefore tracks what it has forwarded since the current worker report and spends `batch_limit` down by it, holding with reason `awaiting_signal` once the step is used up. The next report supersedes the estimate with a measurement and restores the budget, which is why a worker status also re-evaluates the queues (`on_worker_report`) — otherwise a held request would wait for the next completion, and on a ramp from idle nothing has completed yet. Measured feedback latency on dev: **0.21–1.11s, median ~0.9s**, because the worker marks its status dirty when a lane's in-flight count changes rather than waiting for its refresh interval.

The unit of the decision is `AdmissionDecision(can_admit, batch_limit, reason)`. `batch_limit` is how many queued requests one dispatch pass may release — `num_parallel` scaled by the free KV fraction (the same floating figure the panel shows), at least 1 — summed over admissible loaded/running lanes; a backlogged lane never masks an idle ready sibling. Sleeping or starting lanes contribute no budget. An observed model without a ready lane is held with `no_ready_lane`. Without a runtime snapshot, `batch_limit` is `None` and the decision falls back to the parallel-capacity gate alone.

Only an observed engine waiter (`queue_waiting >= 1`) shows that a lane is saturated. A lane with 95% or even 100% reported KV use and no waiter may still accept one request in the next step. The between-report budget and bounded in-flight ledger remain in force, so allowing that step does not release an unlimited burst.

The internal `/logosdb/scheduler_state` response exposes current observations for the agent runner under each model's `engine_lanes`: `lane_id`, `runtime_state`, `requests_running`, and `queue_waiting`. Missing or unusable gauges are `null`, not an idle zero. These observations are separate from the historical aggregates and peaks in `scheduler_signals`. A busy lane must not hide an unbacklogged ready sibling; neither `lane_parallel` nor `max_capacity` states the actual number of spare agent slots.

The provider's `runtime` object includes `session_id`, `runtime_revision`, `observed_at`, `online`, and `cordoned`. `observed_at` is the worker's full runtime observation timestamp. Count-only updates can advance `runtime_revision` and heartbeats without advancing this timestamp; agent growth must therefore use `(session_id, observed_at)` as its measurement marker. A repeated poll is not another observation. The worker's default full refresh is 15 seconds, with more frequent refreshes for active or transitioning lanes. The agent's 30-second freshness window accommodates that default; an operator who increases the worker interval must also adjust the agent freshness window. Expired or missing observations provide no evidence for additional admission. `admission.batch_limit` describes the remaining immediate dispatch step, while `awaiting_signal` means pacing rather than saturation.

Two call sites use it:

- **`try_reserve_capacity`** — the arrival path. A refusal sends the request to the orchestrator queue instead of the worker.
- **`reevaluate_model_queues`** — the batch dispatcher that runs after a lane loads or wakes. Its batch size is `min(parallel_capacity − active, batch_limit)`, so a wake event cannot drain the whole queue onto one worker in a single pass.

> **Operator note.** Logosnode workers ignore `providers.parallel_capacity`, including values saved before live admission was introduced. Their local in-flight ledger allows 200 requests per matching lane that is not stopped or in error, with a bounded fallback of 200 when runtime lane information is unavailable. This is separate from the live KV/queue gate and the per-report dispatch budget described above; `num_parallel` remains a full-context guarantee and dispatch step, not a hard concurrency limit. The scheduler and debug output use this same ledger ceiling (`capacity_source` is `runtime` or `default`). The database column remains available for configured cloud capacity: `NULL` means unconfigured, and numeric values, including 200, remain intact during schema upgrades. No value acts as an unset sentinel. Cloud RPM/TPM handling follows its existing separate paths; this change adds no new cloud concurrency enforcement.

A completion goes through the gate as well. It used to hand the freed slot straight to the next waiter, which treats requests as interchangeable units — a 200-token request finishing frees a sliver of KV cache, which says nothing about whether an 8000-token request queued behind it will fit. Worse, the handover bypassed admission entirely, so under load the engine's own queue was built there rather than by the gate: measured on dev, average engine backlog was 0.12 during the arrival ramp and 0.78 while completions were recycling slots. Capacity is now simply released and the queue re-evaluated, in the same call so nothing waits for the next worker report to make progress.

### Cancelling what was already forwarded

Holding requests back shrinks the window but does not close it: a request that *was* forwarded and whose client then goes away still occupies a lane. On the HTTP path that resolves itself — closing the httpx context closes the connection and vLLM aborts the sequence. Worker requests have no such connection: every request to a worker is multiplexed over one WebSocket, so dropping the local queue only stops the orchestrator from reading. The lane kept generating a response nobody would read, for the full length of the generation.

The bridge therefore carries a `cancel_command` action:

```text
orchestrator                              worker
     │  infer_stream (cmd_id=X)              │
     │─────────────────────────────────────▶ │  relay task X ──▶ lane (httpx stream)
     │  ◀──── stream_chunk … ─────────────── │
     ▽  client disconnects                   │
     │  cancel_command (target_cmd_id=X)     │
     │─────────────────────────────────────▶ │  task X cancelled
     │                                       │    └─ httpx stream closed ──▶ vLLM aborts,
     │  ◀──── command_result {cancelled}──── │       KV blocks freed, in-flight count released
```

Cancelling the relay task is what closes the stream to the lane, and that closed connection is what makes vLLM abort. Details that matter:

- **Both paths.** `infer` (non-streaming) is cancelled the same way; worker command tasks are keyed by `cmd_id` so one request can be targeted without touching its neighbours.
- **Feature-gated.** Only workers that list `cancel_command` in their hello are sent one; an older worker keeps the previous behaviour rather than answering "Unsupported bridge command".
- **Fire-and-forget.** The cancellation is dispatched while a cancelled caller unwinds, so it must not block on the worker answering. The reply only reports whether anything was still running — a cancel racing a completing stream is normal.
- **Deterministic close.** The response generator wraps the worker stream in `contextlib.aclosing`; a bare `async for` would defer the cleanup that sends the cancellation to the async-generator GC hook.

This also keeps the admission signals honest: a ghost generation inflates `requests_running` and KV usage, so without it the gate above would throttle traffic on load that no longer exists.

## 10. Prefix-Cache-Aware Placement

Prefix-affinity scoring applies in **multi-model RESOURCE** ranking (see §5). With several classified models, two warm workers of the same model can still tie on corrected score; a bounded bonus nudges the request back to the worker that last served its stream. Named-model peer ranking (§5) orders by true expected wait instead and does not apply that bonus — equal waits keep the existing GPU/random tie-break.

### Stream identity

A stream is neither a user nor an API key — one key can drive many agent loops at once. Identity is `(api_key_id, actual request prefix)`, hashed into a chain of fixed-size blocks the way an engine hashes its own prefix-cache blocks:

```text
block₁ = H(api_key_id ‖ text[0:B])
blockᵢ = H(blockᵢ₋₁  ‖ text[(i−1)B : iB])
```

The prompt is serialized append-only (preamble fields, then one record per message), so turn *n+1* extends turn *n*'s string rather than rewriting it and the leading block hashes survive. Only whole blocks are hashed — the trailing partial block is dropped, exactly as an engine drops its own. Lookup walks the blocks deepest-first, so the longest shared prefix wins: two conversations under one key that share only a system prompt match on the early blocks and separate as soon as their first user turns differ.

The map (`PrefixAffinityRouter`) is soft state — an in-memory TTL/LRU table. Losing it costs one round of cache misses.

### Scoring

A hit does not pin the request. It adds a bounded bonus to the corrected score:

```text
bonus = weight_span × CORRECTION_STRENGTH × PREFIX_AFFINITY_BONUS_FRACTION
```

At the default `0.25` that is worth roughly 15s of expected wait (penalty saturates at 60s). The stream stays on the familiar worker unless a peer is *meaningfully* faster — the "if cheaply possible" the routing is meant to honour. The bonus applies only to `WARM` candidates, so affinity never wakes a sleeping worker or triggers a cold load just to stay put, and only logosnode placements are recorded: cloud upstreams route internally.

## 11. Configuration

| Parameter | Default | Location | Effect |
|-----------|---------|----------|--------|
| `ettft_enabled` | `True` | Scheduler constructor | Enable/disable ETTFT correction (ablation switch) |
| `CORRECTION_STRENGTH` | `1.5` | `ettft_estimator.py` | Penalty multiplier (higher = more aggressive infrastructure-awareness) |
| `NORMALIZATION_HORIZON_S` | `60.0` | `ettft_estimator.py` | Wait duration at which penalty saturates |
| `OVERHEAD_COLD_S` | `45.0` | `ettft_estimator.py` | Cold load time estimate |
| `OVERHEAD_SLEEPING_S` | `2.5` | `ettft_estimator.py` | Sleep→wake transition estimate |
| `OVERHEAD_RECLAIM_S` | `8.0` | `ettft_estimator.py` | VRAM eviction overhead |
| `LOGOS_PREFIX_AFFINITY_ENABLED` | `true` | env | Master switch; off restores random tie-break placement |
| `BACKEND_QUEUE_PRESSURE_THRESHOLD` | `0` | `logosnode_provider.py` | Engine-side `queue_waiting` tolerated before holding. Derived, not tuned: any value above zero re-introduces the engine-side queueing the gate removes |
| `PREFIX_AFFINITY_BONUS_FRACTION` | `0.25` | `correcting_scheduler.py` | Affinity bonus as a fraction of the maximum ETTFT penalty (~15s of expected wait) |
| `AFFINITY_TTL_S` / `AFFINITY_BLOCK_CHARS` / `AFFINITY_MAX_BLOCKS` / `AFFINITY_MAX_ENTRIES` | `900` / `1024` / `32` / `20000` | `prefix_affinity.py` | Stream-identity granularity and table bounds |

### Metrics

| Metric | Labels | Meaning |
|--------|--------|---------|
| `logos_admission_holds_total` | `reason` = `worker_capacity` \| `backend_queue` \| `awaiting_signal` | Requests kept at orchestrator level instead of forwarded |
| `logos_prefix_affinity_total` | `result` = `hit` \| `miss` \| `honored` \| `diverted` | Affinity lookups and whether the scheduler followed them |
| `logos_worker_cancellations_total` | `result` = `aborted` \| `already_done` \| `unsupported` \| `failed` | Cancellations sent for abandoned requests. `unsupported` counts nodes that still leak ghost generations — the number to watch during a rolling worker upgrade |

Two reporting defects in the existing metrics are fixed alongside:

- **`logos_requests_in_flight` only ever rose.** The gauge was hand-maintained with paired `inc()`/`dec()` calls and the pairing did not hold in either direction: terminal paths that write their own log row (client disconnect, rate-limit and budget rejects) never told the recorder the request had ended — production leaked ~470 of them a day — while a request rejected at classification completed without ever having been enqueued and decremented a count it had never added. The gauge is now *derived* from the map of tracked requests, so neither is expressible, and the failure paths release their request through `_record_log_failure`. A sweep drops anything tracked for more than two hours, so a future missed path degrades into a bounded inaccuracy instead of a number that never comes down.
- **Latency percentiles were pinned to two minutes.** `histogram_quantile` cannot report above the highest *finite* bucket, and `logos_request_duration_seconds` topped out at `120.0`. With 5% of production requests over 120s, p95 sat exactly on that edge and p99 (really ~300s, tail past 1600s) was clamped to 120s outright — which read as a dashboard fault. The upper buckets now run to 3600s, covering the 1200s queue-wait bound plus cold load and generation.
| `DEFAULT_GENERATION_TIME_S` | `3.0` | `ettft_estimator.py` | Per-request generation time for queue wait estimation |
