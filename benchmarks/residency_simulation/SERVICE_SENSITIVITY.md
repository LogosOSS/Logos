# First-token service sensitivity

Use `--lru-service` with [switch_replay](SWITCH_REPLAY.md) to test whether a
scheduler comparison depends on deterministic prefill. Without this option,
the engine keeps the original prompt length divided by a fixed token rate.

From the repository root, point `PACKAGE` at the extracted v3 paper artifact
and `OUT` at a fresh absolute directory. This example uses one new workload
seed. Repeat `--seed` for additional seeds. Keep the same replay test files,
inputs and scheduler settings across the builds being compared.

```sh
python3 -m benchmarks.residency_simulation.switch_replay \
  --package "$PACKAGE" --standby --lru-service --seed 474 --out "$OUT"
(cd logos-orchestrator/go && go test -c -o "$OUT/worker.test" ./worker)
for f in "$OUT"/*.in.json
do
  LOGOS_REPLAY_PATH="${f%.in.json}" "$OUT/worker.test" -test.run='^TestPaperReplay$' -test.v \
    > "${f%.in.json}.log" || exit 1
done
python3 -m benchmarks.residency_simulation.scheduler_summary \
  --variant "Simple=simple:$OUT" --variant "Demand=demand:$OUT" --out "$OUT/summary.json"
```

## Calibration

The new fit uses only Sleep-LRU seed 42. The loader verifies the detailed
results and lane timeline against the artifact manifest for all four traffic
patterns. Of the successful requests with measured time per output token,
1,566 reported an idle model and had a matching copy available around
dispatch. The same worker, lane and process must be idle immediately before
dispatch and serving or ready immediately afterwards. Both readings must
fall within three seconds of dispatch and show no transition or engine
queue. The trace cannot identify which copy actually served the request.

For each model, fit a Theil–Sen line to client TTFT in seconds against prompt
tokens. Constrain the slope to be nonnegative. For negative intercepts use
the median seconds per prompt token through the origin. Estimate log-scale
scatter from the median absolute log ratio divided by the standard normal
75th percentile. Multiply the fitted median by a lognormal draw with this
scatter and zero log mean. The generator starts at `921007 + seed` and
takes one draw per job in arrival order, independent of policy and response
length. Both policies receive identical `service_first_s` values.

The engine applies the draw when initial prefill starts, including after a
wait for a sequence slot. Queuing, load, wake, decode and KV recomputation
retain their original models. The scheduler sees only earlier observations.
All replay modes now timestamp worker reports on the virtual clock so Simple
can measure fresh intervals. The replay still omits TPOT histograms and
therefore cannot model their slowdown signal.

## Independent check on seeds 43 and 44

The table compares conditional medians to client measurements for eligible
idle arrivals. It measures the service model directly, before routing or
sampling a random residual.

| Historical policy | Eligible | Measured p50 ms | Original median absolute error ms | LRU fit median absolute error ms |
|---|---:|---:|---:|---:|
| Sleep-LRU | 2,593 | 299 | 201 | 104 |
| Sleep-Simple | 2,927 | 200 | 248 | 117 |
| Sleep-Demand | 2,235 | 279 | 180 | 72 |
| NoSleep | 1,487 | 419 | 113 | 145 |

The fit includes client overhead and can include residual waiting. It
underestimates the slow end of the idle measurements and transfers poorly
to NoSleep. Use it as a sensitivity check on the paper workload. The
calibration gives limited evidence about substantially longer prompts.
