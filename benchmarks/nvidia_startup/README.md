# Measure vLLM cold start, sleep/wake, Snapshot restore and ModelExpress loading

Use this pilot to decide how to start a fully unloaded Logos model on an NVIDIA worker. It runs one vLLM engine at a time on a dedicated Kubernetes test GPU, using the same weights and persistent cache for every arm. The operator runs it from a workstation with Python 3.10+ and kubectl. The engine is the only checkpointed process. The Logos worker bridge, credentials and scheduler live outside the experiment.

To serve a real static Logos lane from a reusable checkpoint, follow the [Snapshot worker deployment](../../logos-workernode/deploy/snapshot/README.md).

## Prepare a test namespace

- Install [Snapshot v0.3.0](https://github.com/ai-dynamo/snapshot/releases/tag/v0.3.0) in a test cluster with a configured snapshot store. The release requires a compatible NVIDIA driver, GPU Operator, container runtime and a GPU with MIG disabled. Use a single GPU on one node for this pilot. Verify the chart's node agent installed the `profiles/block-iouring.json` seccomp profile on that node and the cluster provides the `nvidia` RuntimeClass.
- Create a dedicated benchmark namespace and a PVC in it. Stage the model and tokenizer at one immutable Hugging Face revision in the standard hub layout under `/cache/huggingface/hub` on that PVC. Grant the engine write access to the compiler-cache directories under `/cache`. Use a vLLM 0.34.0 image with the native checkpoint routes. Pin the image by digest for comparisons.
- Permit the runner to create, read and delete Pods, PodSnapshots and ConfigMaps in the namespace, use `pods/exec`, and read `pods/log`. The runner posts JSON to the local engine from inside its container. The Snapshot agent needs to reach the engine hooks. Restrict other pod ingress using your cluster's network policy. The benchmark enables vLLM development endpoints for sleep/wake and creates no public Service.
- Set aside the namespace and test GPU for the run. The pilot takes a namespaced ConfigMap lock, pins the destination to the same node, and binds the checkpoint to the source pod UID. Each invocation captures its own engine from the pinned revision. For comparable measurements, keep the image, GPU allocation, driver, runtime, cache conditions and storage configuration constant. Record them alongside the result.

## Run

From the repository root, set the shell variables below to the test environment values. Select an existing PVC and an unused report filename. The tracked model, the model revision and the image reference are written into the local report.

```sh
python3 benchmarks/nvidia_startup/run.py \
  --context "$PILOT_CONTEXT" --namespace "$PILOT_NAMESPACE" --node "$PILOT_NODE" \
  --image "$VLLM_IMAGE" --model "$MODEL_REPO" --revision "$MODEL_COMMIT" \
  --cache-claim "$MODEL_CACHE_PVC" --output run-01.json
```

The runner starts an engine, verifies a successful one-token completion, puts it into level-1 sleep, wakes it and repeats the probe. It then prepares the quiescent engine, requests a PodSnapshot and waits for the artifact to become ready. After the source releases its GPU it creates a fresh destination pod. Both the Snapshot controller's restore condition and a successful completion must confirm readiness.

To compare peer-sourced weight loading, prepare a compatible warm donor on a separate GPU and add `--model-express-image "$MX_IMAGE_DIGEST" --model-express-server "$MX_SERVER"`. Use `--rdma-resource "$RDMA_RESOURCE"` when the site's device plugin exposes an extended resource. The receiver uses its own process and the same model revision. The runner verifies a completed main-model RDMA transfer and the client runtime. Use the same compatible client image for the regular vLLM run to isolate the loader's effect. [ModelExpress setup and donor manifest](MODELEXPRESS.md)

A failed restore frees the destination GPU and triggers a new startup. When ModelExpress is configured, the runner tries the warm peer, then falls back to the regular loader if peer loading cannot be verified. The command returns a failure for the original restore and records which fallback actually served the request. This also lets a worker with only one available test GPU exercise the regular fallback without a ModelExpress donor.

## Read the report

| Measurement | Interval or meaning |
| --- | --- |
| `normal_start_to_response_s` | Pod creation through the first completed one-token request, including Kubernetes admission, image pull if needed, engine initialization and the API probe. |
| `wake_to_response_s` | Wake request through the first completed one-token response. |
| `sleep_pod_memory_bytes` | Linux cgroup memory charged to the sleeping engine container, including charged file cache. A missing cgroup-v2 counter yields null. |
| `checkpoint_s` | Engine prepare request through the snapshot object's Ready condition. |
| `restore_to_response_s` | Restore pod creation through its first completed one-token response. |
| `model_express_start_to_response_s`, `model_express_peer_verified` | Receiver pod creation through the first completed one-token response and independent evidence of a complete peer transfer. Read the duration together with the verification result. |
| `failed_restore_to_recovered_response_s` | Time from creating the failed restore pod through the first successful fallback response, including failure detection and GPU release. |

Record snapshot size and storage bandwidth from your snapshot store for the same run. Repeat with representative warm and cold storage/cache conditions and keep those samples in separate groups. A successful response after a restore failure is reported separately. Logos' existing `cold_load_time_s` starts at process spawn with a warm OS page cache. The Kubernetes measurement also includes scheduling and polling. [Logos worker calibration](../../logos-workernode/logos_worker_node/calibration.py)

The runner removes its namespaced resources using a unique run label. The snapshot store follows the installed operator's artifact retention settings. If the workstation terminates before cleanup, inspect the lock and the resources carrying its `logos.ai/snapshot-run` label in the test namespace before removing them. The pre-staged PVC and the separate ModelExpress donor are managed by the operator.

Run the GPU-free regression tests from the repository root with `python3 -m unittest discover -s benchmarks/nvidia_startup -v`.
