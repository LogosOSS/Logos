# Offline vLLM serving predictions

This CPU benchmark compares the `max_num_seqs` settings that Logos can apply to a vLLM lane. It models one Qwen3-8B replica on one reference H200 SXM with the vLLM 0.30.0 operator performance tables bundled in AISim 0.14.0. The Docker image contains the simulator, its model configuration and the tables. The replay runs with networking disabled. No model weights, NVIDIA driver, serving cluster or credentials are required.

## Workload and comparison

The runner samples 32 prompt and generation lengths from the Qwen3.6-35B-A3B distributions in the [public Logos E2E timing profile](../../e2e/harness/gpusim/timing_profiles/dual_ada_v1.json), using seed 42. The sampling follows the [existing E2E schedule](../../e2e/harness/stack/run_performance_benchmark.py). Only token counts are transferred to Qwen3-8B. Each request gets distinct synthetic block IDs. The source profile supplies neither the reference engine's timing nor evidence that this traffic is typical for Qwen3-8B.

Both replays consume the same generated `workload.jsonl` with eight concurrent requests, one tensor-parallel rank, a 2,048-token batch limit and prefix caching disabled. The reference lane admits eight sequences and the comparison lane admits four. These values exercise the sequence limit exposed by [Logos benchmark settings](../../logos-orchestrator/src/logos/benchmarks/configuration.py). Model, hardware, estimator version and load settings live in [scenario.json](scenario.json).

GitHub runs the benchmark on changes to its inputs or workflow and on manual dispatch. The step summary compares predicted p95 time to first token, p95 time per output token and output tokens per simulated second. The `aisim-engine-predictions` artifact includes the replay trace, effective inputs and full `prediction.json` for each case. The job fails when the workload is incomplete, token totals disagree, latency samples are missing, throughput is internally inconsistent or the estimator uses a different performance table.

The simulator measures no Logos application code or physical GPU time. Use deployment measurements before selecting a setting for a worker. The [functional residency simulation](../residency_simulation/README.md) exercises the real orchestrator and worker across residency policies.

## Reproduce from the repository root

```sh
docker build --platform linux/amd64 --tag logos-aisim:local benchmarks/aisim
results=$(mktemp -d)
docker run --rm --platform linux/amd64 --network=none --user "$(id -u):$(id -g)" \
  -v "$results:/output" \
  -v "$PWD/e2e/harness/gpusim/timing_profiles/dual_ada_v1.json:/profile.json:ro" \
  logos-aisim:local /output /profile.json
cat "$results/summary.md"
```

The lock targets the Python and glibc versions in the Linux/amd64 image. The direct dependency refers to the hashed official NVIDIA wheel because the PyPI archive is a download stub. Update the wheel URL and hash together, regenerate the lock with `scripts/lock-requirements.sh`, then replay both cases offline. See the [AISim release](https://github.com/ai-dynamo/aisim/releases/tag/v0.14.0) and its [prediction report contract](https://github.com/ai-dynamo/aisim/blob/v0.14.0/docs/getting-started/understand-results.md).
