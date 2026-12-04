# Orchestrator classifier replay

The Python reference calls `LauraEmbeddingClassifier.encode_text`. The native replay calls MiniLM through the ONNX Runtime C API from Go. The Python safetensors weights (`53aa51172d142c89d9012cce15ae4d6cc0ca6895895114379cacb4fab128d9db`) and the published FP32 ONNX graph (`1de3905029190b398c7d300b530e320cf4b5e7d3dfb9af1429ebd73fd9a16faf`) come from the same model revision. Both use the same WordPiece vocabulary. The six short English and Unicode questions come from the gateway's existing golden fixtures. Every timed call checks all 384 output coordinates against the reference to within 0.00001. Catalog ranking has a separate fixture for allowed models, nullable descriptions, policy thresholds, system tags and named-model requests.

A fresh process handles each arm on the same two Linux/arm64 Docker CPUs with 2 GiB and two compute threads. Two complete passes warm the model, then 24 passes time 144 sequential encodes. The order of the three pairs is Python/Go, Go/Python, Python/Go. The table shows medians of run percentiles in milliseconds. A second replay uses two generated paragraphs, one reaching the 256-token limit. Concurrent scheduling, cold start and GPU inference are outside this microbenchmark.

| CPU encoder and input | Python p50 / p95 / p99 | Go p50 / p95 / p99 |
| --- | ---: | ---: |
| Shared buffers and matrix projection | 5.276 / 6.308 / 6.976 | 5.601 / 6.330 / 10.188 |
| With interpolated GELU | 5.545 / 6.727 / 10.832 | 4.715 / 5.275 / 5.785 |
| ONNX Runtime, short questions | 5.204 / 6.074 / 6.709 | 2.300 / 3.967 / 5.449 |
| ONNX Runtime, paragraphs | 11.990 / 38.944 / 39.210 | 7.843 / 36.044 / 38.950 |

The first candidate exceeded the p99 threshold. After optimizing GELU, p95 and p99 passed in this workload. The largest tolerable increase for either percentile is the greater of 10% or 1 ms. The Python p99 varies between series, so use matched pairs for comparisons. [Initial timings](initial-results.json) · [Final timings and numerical errors](results.json)

The paragraph replay exposed a different result. At the long end the initial implementation spent most of its time in scalar attention. Batched matrix multiplication brought Go p95 down from 206.101 ms to 58.931 ms. The matched Python p95 in the latter run was 37.089 ms. Both p95 and p99 exceeded the gate for this OpenBLAS variant at commit `14054f1ec`. Add `--long` to reproduce this workload. [Initial long-prompt results](initial-paragraph-results.json) · [Optimized long-prompt results](paragraph-results.json)

The final ONNX comparison passed both workloads and the numerical tolerance in all six paired rounds. [Short prompts](onnx-results.json) · [Paragraphs and truncation](onnx-paragraph-results.json)

Run the following from the repository root with a Python 3.11+ host and a local Docker engine. `PYTHON_IMAGE` denotes the existing orchestrator's `e2e` target with the pinned classifier weights. Supply two CPU IDs available to Docker.

```sh
docker build -t logos-classifier-replay -f benchmarks/orchestrator_classifier/Dockerfile .
data=$(mktemp -d)
container=$(docker create "$PYTHON_IMAGE")
docker cp "$container:/app/all-MiniLM-L6-v2" "$data/model"
docker rm "$container"
python3 benchmarks/orchestrator_classifier/measure.py \
  --base cfd5f149ea230b58c5611e14ed18e03e98bdb9b6 --python-image "$PYTHON_IMAGE" \
  --go-image logos-classifier-replay --model "$data/model" --cores 2,3 --output "$data/results.json"
```

The measured reference image supplies Python 3.13, sentence-transformers 5.7.0 and CPU PyTorch 2.14.0. The runner mounts the Python classifier source directly from the specified baseline. The candidate runs native ONNX Runtime 1.32.0 on Linux x86-64 or ARM64. The image verifies the graph, vocabulary and runtime distribution by SHA-256. A build stage extracts the shared library and license notices.
