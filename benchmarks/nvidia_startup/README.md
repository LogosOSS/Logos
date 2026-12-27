# NVIDIA startup benchmarks

Use the [vLLM text server comparison](TEXT_SERVERS.md) to measure Python and Rust process startup, streaming and sleep/wake. The independent comparison below measures worker boot with a persistent FlashInfer cache.

## FlashInfer warmup comparison

`compare_flashinfer.py` measures elapsed wall time from launching the worker's FlashInfer helper in a new interpreter until that process exits. Run it in a disposable Linux worker container on one idle NVIDIA GPU. It uses the container's installed Python, CUDA toolkit and FlashInfer for both source trees. The model arguments select attention shapes. The helper does not load model weights.

Use a local baseline checkout of `main` and the candidate checkout. Record both Git commits, the local image ID, GPU model and driver with the result. Set `BASELINE_WORKER` and `CANDIDATE_WORKER` to the absolute `logos-workernode` directory in each checkout, `WORKER_IMAGE_ID` to the ID of an existing local NVIDIA worker image and `BENCH_GPU` to the index of the idle GPU. From the candidate repository root run

```sh
docker run --rm --pull=never --network=none --gpus "device=${BENCH_GPU}" \
  --volume "$BASELINE_WORKER:/baseline:ro" \
  --volume "$CANDIDATE_WORKER:/candidate:ro" \
  --volume "$PWD/benchmarks/nvidia_startup:/bench:ro" \
  --entrypoint /opt/venv/bin/python "$WORKER_IMAGE_ID" \
  /bench/compare_flashinfer.py --baseline /baseline --candidate /candidate
```

The default selectors are `Qwen/Qwen2.5-Coder-7B-Instruct-AWQ` and `Qwen/Qwen2.5-Coder-14B-Instruct-AWQ`. Repeat `--model` to select other shapes. Set `--pairs` for more samples or `--timeout` to allow a longer initial compilation. The default timeout is 300 seconds per helper process.

1. The baseline warms a fresh private cache. The candidate runs on those same kernels to establish its verification receipt. The candidate time under `upgrade_seconds` represents an upgrade with existing kernels.
2. The benchmark launches three baseline/candidate pairs using that cache. The first pair starts with the baseline, the second with the candidate and the third with the baseline. Baseline samples must report completed kernel counts. The baseline counts a successful single-decode fallback toward its single-prefill total. The candidate writes a receipt only after the actual single-prefill and batch-prefill kernels succeeded. Candidate samples must report a verified cache hit. A skipped CUDA run, incomplete counts, missing receipt or failed helper exits the benchmark with an error.
3. The candidate then warms another empty cache. Compare the two fresh installations in `empty_cache_seconds`. The next start must be a verified hit and appears in `repeat_after_install_seconds`. Both caches are temporary.
4. Only paired restarts contribute to the median. The JSON report includes every timed sample and `median_seconds_saved` (baseline minus candidate). A negative value means the candidate was slower. Run several comparisons before interpreting a small difference between cold starts.

These times cover Python startup and all work of the FlashInfer helper. Measuring total worker readiness, a cold vLLM load or time to first token requires a separate worker or inference benchmark.

Run the CPU-only contract tests from the repository root with `python3 -m unittest discover -s benchmarks/nvidia_startup/tests`. The tests launch fixture helpers in temporary package directories.
