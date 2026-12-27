# Replaying the historical residency experiment

The short GitHub Actions run checks integration. Its 25 requests per pattern,
run-ID seed, single burst, grouped sequential models and independent prompt and
response samples from successful requests cannot recreate the paper's queues.
It also starts a fresh stack for each case. Keep it small for pull requests.

Use the offline replay below to test the workload and queueing assumptions
against the **historical** Simple, Demand and LRU measurements. It runs the
archived capacity planner on a virtual clock. It makes no HTTP requests and
does not exercise the current Logos scheduler.

## Reproduce from the repository root

Use an extracted v3 replication package with `runtime-source/orchestrator`
and `results/seed{42,43,44}/SHA256SUMS.json`. Set `PACKAGE` to its root.
The replay uses the Python standard library (tested on 3.13.18 and 3.14.4).
Only the allowlisted historical modules in [paper_runtime.py](paper_runtime.py)
are imported after checking their combined source digest. The input files are
checked against the package manifests. Use a fresh process for each variant.

```sh
export PYTHONHASHSEED=0
out=benchmarks/residency_simulation/reports/paper
for mode in observed control long slow simple demand control-simple control-demand
do
  python3 -m benchmarks.residency_simulation.paper_replay \
    --package "$PACKAGE" --out "$out" --mode "$mode" || exit 1
done
```

Each `<mode>.csv` pairs archived and simulated metrics by seed, policy and
pattern. Filter `pattern=pooled` and take the median across seeds for each
source and policy to reproduce the first table. The JSON files also contain
input digests, event counts, arrival discrepancies and pairwise agreement.
Only numeric workload data, model identifiers and provenance are exported.
Keep the package and generated reports local.

## What is replayed

- Two nodes with two 48 GiB GPUs each. Five models, one split across two
  devices. Use the measured resident footprints and KV token capacities,
  plus the control's pre-run wake, cold-load and sleeping-memory calibration.
- Three seeds (42, 43, 44), four consecutive patterns, 1,500 requests per
  pattern, 300 per model, nominally 0.3 requests/s, independent of responses.
  The original shuffle determines the model for each GSM8K task. No task text
  is needed. The 54,000 model assignments match the three reference policies.
  The maximum difference from recorded relative client sends was 4.677 s
  over profiles lasting roughly 5,000 s. Dispatch jitter is omitted.
- Burst sends five together every 16.67 s. Sequential sends one every 3.33 s
  in shuffled order. Poisson uses exponential intervals **and** the driver's
  per-row earliest send time. Mixed starts three streams of 500 at one third
  the rate. The offset floor delays its first Poisson row until 1,666.67 s.
  This changes where queues form. See [the generator](../../e2e/harness/paper_workload.py).
- Initialize from each policy's final pre-traffic snapshot per node. Never
  replay residency decisions observed during the measured traffic. Preserve
  state across patterns with an assumed 90 s gap, exceeding the 60 s idle
  threshold like the observed gaps. Warm-up requests are omitted.
- Run the historical capacity planning cycle, demand tracker and memory
  ledgers against simulated queue and lane state. Model drain, sleep, wake,
  replica loading, KV pressure, preemption, prefix recomputation and the
  3,600 s client deadline. Assume 1 s for sleep/stop and 0.1 s for coalesced
  dispatch feedback. The historical estimator ranks ready peers for the
  non-Simple policies using a surrogate scheduler view. Full routing, latency
  history, concurrent prefill contention, network and host jitter are omitted.

## Calibration and independence

Use only the separate NoSleep arm of seed 42 for fitting. The four cells give
5,847 complete streams and 27 context-limited length pairs. The remaining
126 streams have insufficient data for joint sampling. Decode time per token
uses the median by model and concurrent streams (1, 2–4, 5–16, 17+), inferred
from same-model overlap at the midpoint of each completed decode. These are
proxies for batch sizes. Prefill uses the existing `dual_ada_v1.json` fast
decile proxy, including protocol overhead. No Simple, Demand or LRU wait
times, outcome lengths or target rankings are used to fit the service model.

- `observed` refers to the observed **initial placement**. Independently
  resample joint prompt and output lengths per model using seed 42's library.
  Reuse each task's draw across patterns and policies. Seeds 43 and 44 are
  outside the fit, though initial placements are still observed.
- `control` uses NoSleep lengths for the same tasks and patterns in each seed.
  Of 18,000 pairs, 17,706 are available. For the other 294, use another
  occurrence of the task for prompt length and its median available response
  length. Assume context exhaustion for 20 of those with at least 1,800 s of
  observed decode. This checks sensitivity to workload composition and is
  conditional on the control data, including for seeds 43 and 44.
- `long` adds context-limited streams at the empirical per-model rate of six
  censored long decodes from seed 42. `slow` delays feedback to 1 s.
- `simple` and `demand` give every policy the corresponding common initial
  placement with resampled lengths. `control-simple` and `control-demand`
  apply the same change to the control lengths. All eight variants reuse
  the same reference outcomes. They are sensitivity checks, not independent
  replications.

## Historical validation

TTFT is measured from client dispatch to the first content or reasoning
delta, including queueing. The virtual equivalent ends at first prefill
completion. The table shows medians of three per-seed summaries, each pooling
four patterns (6,000 requests). Percentiles in seconds use linear interpolation
over completed responses only (2xx with no error). The 10 s column counts
completed requests with TTFT at most 10 s over **all** submissions. RPS divides
successes by the sum of profile durations including the final drain, excluding
inter-profile gaps. Reports also include last-token latency, output tokens/s
and `all_p99` with incomplete streams counted at the deadline.

| Source | Policy | p50 s | p95 s | p99 s | Within 10 s | Completed | RPS |
|---|---|---:|---:|---:|---:|---:|---:|
| Paper | Simple | 0.537 | 64.9 | 1788.9 | 72.77% | 99.53% | 0.204 |
| Paper | Demand | 1.068 | 1436.1 | 1979.5 | 60.87% | 99.55% | 0.243 |
| Paper | LRU | 1.612 | 769.8 | 2396.8 | 61.12% | 99.47% | 0.233 |
| Control lengths | Simple | 0.495 | 844.7 | 2456.7 | 78.37% | 99.45% | 0.251 |
| Control lengths | Demand | 0.590 | 1375.5 | 2673.8 | 60.62% | 99.43% | 0.243 |
| Control lengths | LRU | 0.568 | 1386.8 | 2592.7 | 57.93% | 99.43% | 0.248 |
| Resampled | Simple | 0.571 | 21.6 | 126.1 | 82.57% | 99.47% | 0.272 |
| Resampled | Demand | 0.500 | 802.4 | 2059.7 | 67.55% | 99.33% | 0.262 |
| Resampled | LRU | 0.980 | 533.3 | 1427.4 | 67.22% | 99.47% | 0.274 |

Each entry below gives the number of times the Simple versus Demand ordering
matched the measurements **within** a seed (out of 3) and within a seed and
pattern (out of 12). Ties receive no credit. Median summaries alone can hide
reversals. Historical Simple led on p50 and the 10 s metric in all three seeds.
Demand completed more requests per second than Simple in all three.

| Mode | p50 | p95 | p99 | Within 10 s | Completed | RPS |
|---|---:|---:|---:|---:|---:|---:|
| observed | 1 / 4 | 3 / 8 | 2 / 7 | 3 / 10 | 0 / 1 | 0 / 5 |
| control | 3 / 9 | 2 / 5 | 1 / 4 | 3 / 11 | 0 / 1 | 2 / 8 |
| long | 2 / 5 | 3 / 7 | 2 / 6 | 3 / 10 | 0 / 1 | 0 / 6 |
| slow | 3 / 7 | 3 / 8 | 2 / 7 | 3 / 10 | 0 / 0 | 2 / 7 |
| simple | 2 / 4 | 3 / 8 | 2 / 7 | 3 / 10 | 0 / 1 | 0 / 6 |
| demand | 0 / 4 | 3 / 8 | 2 / 7 | 3 / 10 | 0 / 1 | 0 / 5 |
| control-simple | 2 / 7 | 2 / 6 | 2 / 6 | 3 / 10 | 0 / 1 | 1 / 8 |
| control-demand | 3 / 10 | 3 / 6 | 1 / 5 | 3 / 10 | 0 / 1 | 2 / 7 |

With control lengths all nine seed/policy p99 values are within a factor of
two (median factor 1.35). The p95 error factor reaches 19.6. For seeds 43
and 44 the control predicts only 1 of 8 per-pattern p99 comparisons correctly.
With resampling, Simple's median p99 drops from the measured 1,789 s to 126 s.
The 10 s ordering is robust in this experiment. Tail latency, completion and
throughput rankings remain unreliable. Demand and Simple also differ in
eviction, draining and replication. This experiment cannot isolate estimator
quality or justify a scheduler change. A forecast error comparison needs a
decision timestamp and a first-content timestamp on a common clock.

## Reusing the inputs with AISim

The existing `harness.stack.run_performance_benchmark` accepts
`--paper-workload PATH --seed 42 --seed 43 --seed 44` in place of the CI
seed and request-count options. Supply `paper-workload.json` for resampling
or `control-workload.json` for the paired lengths. Use `--rate 0.3`.
Compare `paper_schedule_sha256` before comparing policies. Each case still
starts a fresh stack with synthetic text, AISim lane timings and scaled wall
time. These are the same **inputs**. The historical virtual-time results
above cannot be compared directly to those HTTP timings. No live stack is
needed to validate the input adapter.

```sh
e2e/.venv/bin/python -m pytest -q benchmarks/residency_simulation/tests
(cd e2e && .venv/bin/python -m pytest -q tests/gpu/test_paper_workload.py tests/gpu/test_performance_benchmark.py)
```
