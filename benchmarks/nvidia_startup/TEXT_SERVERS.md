# Compare the Python and Rust vLLM text API servers

Run one command per trial inside a disposable Linux worker container with one idle NVIDIA GPU, an isolated network with loopback only, and the same vLLM installation for both servers. The vLLM 0.36.0 runtime must include its matching Rust executable. The comparison runs one engine process group per invocation. It leaves the model cache contents in place and shuts down the group at the end of the run.

Set `HF_HOME` to an existing Hugging Face cache containing the model, tokenizer and weights at one full model commit. Set `MODEL_REPO` to its `owner/repository` and `MODEL_COMMIT` to that lowercase 40-character revision. Run from the repository root with the worker image's Python interpreter. The program binds the server to loopback, disables Hugging Face online access and uses only generated text prompts. Each JSON report goes to stdout. Server diagnostics go to stderr when the engine stops.

```sh
python3 benchmarks/nvidia_startup/compare_text_servers.py \
  --model "$MODEL_REPO" --revision "$MODEL_COMMIT" --server baseline > baseline.json
python3 benchmarks/nvidia_startup/compare_text_servers.py \
  --model "$MODEL_REPO" --revision "$MODEL_COMMIT" --server python > python.json
python3 benchmarks/nvidia_startup/compare_text_servers.py \
  --model "$MODEL_REPO" --revision "$MODEL_COMMIT" --server rust > rust.json
```

The first two trials measure the effect of a default rollout. The baseline uses vLLM 0.36.0's default Python API with the server selector unset. The second explicitly selects Python. Report the third trial separately as the opt-in Rust result. Only the Rust trial adds `--language-model-only`. Use a text checkpoint that passed the calibration preflight. Run the three arms in fresh containers and reverse their order on the next pass.

The trials share a tokenizer revision, one GPU, eager execution, a 1 GiB KV cache, a 4096-token context and Triton attention. The program reports the engine arguments and verifies the selected server against its live `/version` response. Both servers receive a media allowlist containing a single reserved, unresolvable domain. The redirect setting is enabled for Rust compatibility. The network-isolated container and text-only workload keep media retrieval outside the measurement.

To compare local weight loading, use the Python command above as the native baseline. Run both trials in the same image with ModelExpress 0.8.0 and InstantTensor preinstalled, using local safetensors weights. The default `--loader native` uses vLLM's automatic weight format and disables external vLLM plugins. The ModelExpress trial enables only its vLLM loader plugin, sets `MX_P2P_METADATA=0` and `MX_INSTANT_TENSOR=1`, and clears inherited ModelExpress settings, including remote model URIs and discovery endpoints.

```sh
python3 benchmarks/nvidia_startup/compare_text_servers.py \
  --model "$MODEL_REPO" --revision "$MODEL_COMMIT" --server python --loader modelexpress > modelexpress.json
```

The ModelExpress result requires its rank-zero worker to select InstantTensor and confirm that it applied the weights before vLLM reports the model-load duration. Any fallback invalidates the run. This trial loads files during process startup. Level-1 sleep offloads weights to host memory, so the subsequent wake measures their restoration from memory.

| JSON field | Measurement |
| --- | --- |
| `process_start.ready_seconds` | Process launch until the first successful loopback health check. |
| `process_start.model_loading_seconds` | vLLM's GPU model-runner load timer for the new process, in seconds. It includes weight loading and the runner's model initialization work. |
| `process_start.first_completion_seconds` | Process launch through the first validated single-token completion, including health, version and awake-state checks. |
| `process_start.first_completion_request_seconds` | The single completion request alone. |
| `warm_before_sleep` | Ten sequential eight-token chat streams after two untimed warmup streams. Each sample records time to the first nonempty text delta and duration through the terminal SSE event, in milliseconds. |
| `sleep_seconds` | Level-1 sleep request through observed sleeping state. |
| `wake_and_reset_seconds` | Wake request through observed awake state and a successful `/reset_mm_cache`. |
| `warm_after_wake` | Ten more streams after a validated post-wake completion. The report gives separate medians for this phase. |

Each stream must return the requested model, visible text, a finish reason, exactly eight generated tokens in the usage event and `[DONE]`. A model that ends the fixed prompt early fails the workload check. Missing stages produce an error and a nonzero exit. The startup deadline defaults to 210 seconds and can be set with `--startup-timeout`.

Here “process start” means a newly launched vLLM instance. Host page caches, persistent compiler caches and model files are separate. For paired trials, use the same prepared caches and hardware, alternate launch order and report that cache preparation with both results. The workload repeats one prompt with prefix caching enabled. These latencies describe sequential text inference at that cache state.

Run the GPU-free contract tests with `python3 -m unittest discover -s benchmarks/nvidia_startup/tests -p test_compare_text_servers.py`.
