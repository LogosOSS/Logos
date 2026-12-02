# AISim in the residency benchmark

Each simulated vLLM lane in the [residency performance comparison](../../e2e/tests/benchmark/README.md#synthetic-performance-comparison)
runs one AISim 0.14.0 vLLM scheduler. The real Logos orchestrator selects the worker and decides which models stay resident.
The real worker starts, sleeps and wakes each lane. When a request reaches that lane, AISim receives its prompt and generation
lengths, schedules forward passes and releases tokens back through the HTTP stream. Concurrent requests share the same engine.

## What CI sends

Each policy receives the same four schedules with 25 requests each and seed 42. Every schedule includes five requests for
each of Qwen3.6-35B-A3B, Llama-3.1-8B-Instruct, Gemma-3-12B, Phi-4-reasoning and Gemma-3-4B. Burst submits all 25 together.
Poisson draws the gaps between arrivals. Sequential groups by model at uniformly spaced arrivals. Mixed starts with a burst
and spaces the remaining arrivals with exponential gaps. The nominal arrival rate is 0.3 requests per simulated second.

The [public timing profile](../../e2e/harness/gpusim/timing_profiles/dual_ada_v1.json) retains token counts from 799 successful
requests in the five-model benchmark on 28 October 2026. Four models have 160 observations each and Phi has 159. For each model,
the [schedule generator](../../e2e/harness/stack/run_performance_benchmark.py) independently samples a prompt length and an
output length with replacement. It constructs synthetic prompt text and sets the output token limit. Original prompt text,
arrival timestamps and observed prompt/output pairings are unavailable. For example, the first Poisson request for seed 42
is a Qwen request with 87 input and 320 output tokens. Seed 42 and the pattern-specific seed derivation reproduce that request
for all three policies.

| CI schedule | Input tokens | Output tokens |
| --- | ---: | ---: |
| Burst | 3,605 | 9,736 |
| Poisson | 3,646 | 8,326 |
| Sequential | 3,575 | 7,372 |
| Mixed | 3,788 | 9,206 |

## Where time comes from

The public profile describes two workers with two RTX 6000 Ada GPUs each. AISim's bundled operator tables lack that GPU.
The [engine adapter](src/main.rs) therefore supplies AISim's public `TimingModel` interface with the existing Logos calibrations:

- Prefill uses the profile's prompt-token rate, estimated from the fastest decile of observed time to first token. Decode
  uses the inverse median time per output token.
- A batch of `n` sequences uses the profile's multiplier `1 + 0.15 × (n − 1)` on its per-sequence time. This is a declared
  concurrency assumption. AISim chooses the tokens, requests and batch size of each forward pass.
- The eight-sequence ceiling from the comparison remains in effect alongside the lane's context, token-batch and block-size
  settings. The logical block budget can hold one full context. Original observations contain no cache keys or prefix-reuse
  measurements, so prefix reuse is disabled in this workload. The worker's separate VRAM ledger still enforces the calibrated
  card limits for residency decisions.
- Cold start and wake keep their existing model-specific timings. Arrival intervals, engine passes and planner timers use
  the configured time factor. Process startup, HTTP and operating-system scheduling consume wall time.

CI measures completed streaming responses, time to first and last token, and time to outcome through Logos. Its report
also records observed cold starts, wakes, sleeps and lane switches. These measurements support comparisons among `demand`,
`lru` and `simple` under the same synthetic load. Physical GPU sizing requires target-hardware measurements.
The [AISim engine API](https://github.com/ai-dynamo/aisim/blob/v0.14.0/crates/core/src/engine/runtime.rs)
and [timing interface](https://github.com/ai-dynamo/aisim/blob/v0.14.0/crates/core/src/engine/timing.rs) describe the
engine boundary.

## Build and run

The performance runner builds the Linux executable using Docker when `E2E_AISIM_LANE_BINARY` is unset. CI builds the
executable once and supplies the same bytes to all policy runs. To build it explicitly on the Docker engine's architecture:

```sh
docker build --output type=local,dest=/tmp/logos-aisim benchmarks/aisim
export E2E_AISIM_LANE_BINARY=/tmp/logos-aisim/logos-aisim-lane
```

The build runs the Rust tests and uses the committed Cargo lock. The helper is installed only in the simulated
performance lanes. For the complete comparison, run the [E2E performance runner](../../e2e/tests/benchmark/README.md#synthetic-performance-comparison).
