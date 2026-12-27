# Serve a static Logos lane from an NVIDIA Snapshot

The operator starts one fixed model on one dedicated Kubernetes NVIDIA GPU. A fresh Logos worker connects to the orchestrator and forwards traffic to vLLM over the pod's loopback interface. The Snapshot contains only the vLLM engine. Logos credentials, provider identity, and WebSocket connections enter the serving pod through a separate worker container.

Use this path when the model, engine arguments, GPU and calibration are known ahead of time. A running pod supports text generation and level-1 sleep/wake. Level 2 discards model parameters and requires a separate weight reload, so this lane accepts only level 1. [vLLM sleep levels](https://docs.vllm.ai/en/v0.34.0/features/sleep_mode/#sleep-levels) To change the model, drain the worker and start a new pod. The statically attached worker never spawns a second engine to reclaim its GPU. Existing standalone and multi-model workers retain their usual lifecycle.

## Prepare the namespace, artifacts and provider

- Provide a dedicated node with exactly one unshared NVIDIA GPU, MIG disabled (on MIG-capable cards the GPU Operator must report `all-disabled` and `success`), GPU Operator 26.3+, driver 580+, current GPU Feature Discovery product/memory/compute and full driver/CUDA-version labels, the NVIDIA runtime class and its `profiles/block-iouring.json` seccomp profile. Install Snapshot v0.3.0 with a working checkpoint store and node agent. Use Linux with a compatible driver and runtime. [Snapshot installation and prerequisites](https://github.com/ai-dynamo/snapshot/tree/v0.3.0)
- Stage the model and tokenizer at one immutable Hugging Face commit in the model PVC under `/cache/huggingface/hub`. Keep that revision's objects intact. The engine writes its compiler caches on this PVC. Supply a separate PVC for the worker's `/app/data`, writable by UID/GID 65534. The worker runs with a read-only root filesystem and uses a private temporary volume. Use a vLLM 0.34.0 image with the checkpoint control API and a Logos worker image containing attached-engine support, both by digest.
- Use an existing Logos provider identity dedicated to this worker. In the regular worker configuration, calibrate the same model on the same GPU, vLLM version, model revision and effective settings. Record the active central calibration ID for that provider and model. Keep the active central model list, overrides and vLLM node settings consistent with the fixed pod configuration. The static lane advertises one concurrent request. Drain and stop the regular worker before transferring the identity to this pod. The attached worker requires a current, calibrated model profile with that ID and positive measured residency.
- In the namespace create a Secret containing the normal `LOGOS_URL` and `LOGOS_API_KEY` entries for this provider. Keep values in your credential-management workflow. Only the worker container receives these keys.
- Use a CNI enforcing Kubernetes NetworkPolicy. Apply the supplied ingress policy in the dedicated namespace. The Snapshot v0.3.0 agent uses the node network. Confirm node-local kubelet probes and agent hooks are reachable while unrelated pods cannot reach either container. Check that other additive policies in the namespace do not open ingress. Both normal data and control traffic to Logos use the worker's outbound connection. [Upstream node-agent manifest](https://github.com/ai-dynamo/snapshot/blob/v0.3.0/charts/snapshot/templates/daemonset.yaml)
- Run the commands from the repository root on Linux or macOS with Python 3.10+ and kubectl. Keep receipt and reconciliation files on a local filesystem with POSIX file locking. The operator reads the selected Node, PVC and policy. Grant create/get/list/watch/delete on pods and namespaced PodSnapshots and create on pods/exec in the dedicated namespace. Reconciliation deletes an individual namespaced pod through the ordinary pods API with UID and resourceVersion preconditions. A concurrent change returns HTTP 409 and prevents replacement. [Kubernetes DeleteOptions](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.36/#deleteoptions-v1-meta) It never needs permission to read the Secret's values.

```bash
kubectl --context "$SNAPSHOT_CONTEXT" --namespace "$SNAPSHOT_NAMESPACE" \
  apply -f logos-workernode/deploy/snapshot/ingress.yaml

engine=(--context "$SNAPSHOT_CONTEXT" --namespace "$SNAPSHOT_NAMESPACE" \
  --node "$GPU_NODE" --image "$ENGINE_IMAGE_DIGEST" --model "$MODEL_REPO" \
  --revision "$MODEL_COMMIT" --cache-claim "$MODEL_CACHE_PVC" --api-server rust)
operator=logos-workernode/deploy/snapshot/serve.py
```

This example selects vLLM's Rust API server for a dedicated text-generation lane. Use a digest-pinned engine image containing both vLLM and its matching `vllm-rs` binary, and use that build for calibration, capture and cold startup. The operator sets `VLLM_USE_RUST_FRONTEND=1` and passes `--language-model-only`. Both model and tokenizer use the supplied commit. The profile handles OpenAI text completions and chat completions. Route workloads requiring native Anthropic Messages, embeddings or audio APIs to a provider that implements them. [vLLM model and tokenizer revisions](https://github.com/vllm-project/vllm/blob/v0.34.0/rust/src/cmd/src/cli/model.rs#L54-L95) · [Rust HTTP routes](https://github.com/vllm-project/vllm/blob/v0.34.0/rust/src/server/src/routes.rs#L142-L172)

`--api-server python` is the default and works with existing Python capture receipts. Changing API servers requires a fresh calibration, capture receipt and serving state file. Calibrate the Rust profile with vLLM **0.34.0** and its **0.34.0** Rust API server. The attached worker checks the central measurement's configuration fingerprint and vLLM version before it advertises capacity. Capture, restore, cold startup and worker attachment require the live engine's `/version` to report `0.34.0` for both components. A failed restore can fall back to a cold start using the same Rust build. [vLLM version response](https://github.com/vllm-project/vllm/blob/v0.34.0/rust/src/server/src/routes/version.rs#L11-L26)

## Build the calibration and sidecar worker

Use the `worker-snapshot` Docker target for both steps. It packages the Python worker that can attach to the pod engine. The default Linux image runs the Go control process and uses its own vLLM release. Set `SNAPSHOT_RUNTIME` to an approved Linux/AMD64 Logos NVIDIA worker image with vLLM 0.34.0, including its registry, repository and `@sha256:` digest. The build checks the installed version and imports the adapter without network access.

```bash
docker buildx build --platform linux/amd64 --load \
  --build-context "vllm-runtime=docker-image://${SNAPSHOT_RUNTIME}" \
  --build-arg "GIT_SHA=$(git rev-parse HEAD)" --target worker-snapshot \
  -t logos-worker-snapshot:local logos-workernode
```

Publish this built worker in the deployment registry and use its digest for `WORKER_IMAGE_DIGEST`. Use the same vLLM build in the separate engine container. The optional ModelExpress image uses the standard Linux engine release and has no role in this deployment.

## Calibrate the exact engine configuration

Set the resource budget for this model and GPU once. For example, a two-GiB KV cache with a 4096-token context can be requested as follows:

```bash
engine+=(--engine-arg=--kv-cache-memory-bytes=2G --engine-arg=--max-model-len=4096)
python3 "$operator" calibration-config "${engine[@]}" > "$CALIBRATION_CONFIG"
```

The exported JSON is a complete normal-worker `config.yml`. It can be generated offline. Use this file on the dedicated normal calibration worker, providing its ordinary `LOGOS_URL` and `LOGOS_API_KEY` separately. Use the same `engine` array for capture, restore and recovery. If Logos already holds this provider's model configuration, update its model entry and overrides to the generated values in Logos before calibrating. A change to an already-imported local file alone does not update the central entry. Keep node-wide extra arguments empty.

The export sets `calibration_kv_cache_memory_bytes` and `calibration_fixed_max_model_len` in the model overrides. The normal worker measures a single TP=1 launch on the selected GPU. Expose one GPU to the calibration worker or select one GPU index explicitly. The probe reads the model's actual context from `/v1/models`. An explicit context must match exactly. A configured value of `0` preserves vLLM's `auto` setting and records the context the engine selected. An engine that requires different arguments fails this measurement.

When upgrading an older configuration, regenerate the calibration file, update the central overrides, and run a fresh measurement. The engine capture receipt remains usable when the engine arguments, image and hardware still match. Drain the existing worker before switching to the new calibration ID and a fresh serving state file.

Deploy the orchestrator and worker with calibration identity support before activating a Rust lane. The orchestrator reads the fingerprint and vLLM version from the immutable calibration linked to the selected ID. If this evidence is missing, calibrate the exported Rust configuration again and use the new ID.

The supported profile fixes TP=1, max-num-seqs=1, one advertised concurrent request, prefix caching on and level-1 sleep enabled. Select sleep level 1 for the calibration run. The defaults are dtype `auto`, GPU memory utilization `0.9`, a fixed `1G` KV cache, auto-sized context, `TRITON_ATTN` attention and CUDA graphs enabled. The worker's calibration plan carries the model and tokenizer revision in `model_overrides.extra_args`. Capture and cold fallback pass those same revisions and memory settings to vLLM.

| Engine argument supported by the operator | Values |
| --- | --- |
| `--kv-cache-memory-bytes` | Positive whole MiB (`M`) or GiB (`G`). Choose a budget that fits model weights and the selected context on this GPU. |
| `--max-model-len` | `auto` or a positive token count. The attached engine's actual context must agree with the measured central profile. |
| `--gpu-memory-utilization` | `0.1` through `1.0`. Keep the same reservation threshold during calibration and serving. |
| `--dtype`, `--attention-config.backend` | `auto`, `float16` or `bfloat16`; choose a supported attention backend from `TRITON_ATTN`, `FLASH_ATTN`, `FLASHINFER`. |
| `--enforce-eager`, `--seed` | Optionally disable CUDA graphs or pass one integer seed to both engines. |

The supported profile uses models' built-in generation settings and has automatic tool choice disabled. Other flags, including model aliases, alternate weights or tokenizers, parallelism overrides and configuration files, are rejected. After calibration, record the active central calibration ID for this provider and model. The sidecar checks the measured TP, fixed KV size, eager mode, actual context and any sequence cap returned by calibration before reporting capacity.

## Capture once, then serve

The operations user owns the local receipt and journal directory. The default is `~/.local/state/logos-snapshot`. Set `LOGOS_SNAPSHOT_STATE_DIR` to an absolute path to use a different directory and keep it private to the service account (mode `0700`). Set `CAPTURE_RECEIPT` and `SERVING_STATE` to distinct JSON filenames inside that directory, for example `capture.json` and `lane.json`. The timer must use the same directory as the capture command. To retain an existing pair of records, point the environment variable at their private directory or move them there before starting reconciliation.

```bash
python3 "$operator" capture "${engine[@]}" --receipt "$CAPTURE_RECEIPT"

python3 "$operator" reconcile "${engine[@]}" --receipt "$CAPTURE_RECEIPT" \
  --state-file "$SERVING_STATE" \
  --worker-image "$WORKER_IMAGE_DIGEST" --worker-secret "$WORKER_SECRET" \
  --state-claim "$WORKER_STATE_PVC" --calibration-id "$CALIBRATION_ID"
```

Capture starts an engine without credentials, verifies one generated token, prepares the engine, and waits for a bound, ready snapshot. It then deletes its own source pod and writes a new local JSON receipt. Preserve this file with the infrastructure configuration. It binds the unique snapshot name and UID, source-pod UID and content name to the requested engine spec, node UID, GPU product, compute capability, driver, CUDA runtime, kernel/container runtime, cache PVC UID and backing volume. Missing required GPU labels stop the operation. [GPU Feature Discovery labels](https://github.com/NVIDIA/k8s-device-plugin/blob/main/docs/gpu-feature-discovery/README.md) Capture is for a quiescent synthetic source. Running it against this namespace while the serving pod exists fails at pod creation.

Both serving commands check the receipt against the live artifact before creating the destination and check it again after observing `nvidia.com/Restored` and a successful one-token inference. The sidecar starts the regular worker only after these checks. A missing/replaced snapshot binding, incompatible restore or failed engine test selects ordinary vLLM cold startup on the verified configuration. If the requested model configuration, GPU or driver differs from the capture, recalibrate and capture again before starting. The upstream controller independently checks restore compatibility. [Snapshot compatibility checks](https://github.com/ai-dynamo/snapshot/tree/v0.3.0/api/compat) Any created restore pod must finish deletion before the cold pod can start. Both modes use the same authenticated Logos bridge. The command prints `mode`, the serving pod UID and any restore error as JSON, and leaves a healthy pod running.

Kubernetes readiness uses the worker's `/health/attached` endpoint on port 8080. It covers the validated engine, matching central calibration and the authenticated connection to Logos. A central profile or authentication failure after activation returns an error and retains the pod for inspection. Use worker logs and the provider's runtime status to diagnose it. Make an authorized request through the normal Logos gateway to verify routing for your own team and model.

## Recover after a worker or pod exits

Use the same `reconcile` command periodically from the operations host that owns the kubeconfig, capture receipt and serving state file. It records the new pod UID, random run label and configuration identity before activating its worker. Repeated healthy checks only read pod state. If the owned pod is absent, reconciliation starts a replacement. If the pod is unready and Kubernetes confirms that its engine or worker process terminated, reconciliation gracefully deletes that exact UID with a resource-version precondition, waits for deletion, and tries restore/cold startup again. A foreign pod, an uncertain node, a changed desired configuration or failed readiness without process termination requires operator inspection.

For example, save the `engine` array, the site variable assignments and the single `reconcile` invocation in an executable operations script using absolute paths. Install the following units under `~/.config/systemd/user/` on an existing Linux operations host where the user manager runs after boot. This uses the same kubeconfig and RBAC as the manual command.

`logos-snapshot-lane.service`

```ini
[Unit]
Description=Reconcile the dedicated Logos Snapshot lane
[Service]
Type=oneshot
ExecStart=%h/.local/bin/reconcile-logos-snapshot
```

`logos-snapshot-lane.timer`

```ini
[Unit]
Description=Check the dedicated Logos Snapshot lane
[Timer]
OnBootSec=30s
OnUnitInactiveSec=1min
[Install]
WantedBy=timers.target
```

Enable it with `systemctl --user daemon-reload` and `systemctl --user enable --now logos-snapshot-lane.timer`. Check failures in the user service journal. The worker's normal level-1 sleep and a temporary Logos connection outage do not trigger pod replacement.

## Drain, remove and repeat

A single pod name, `logos-snapshot-lane`, reserves this lane in the namespace. The one-time `serve` command refuses any existing pod. To decommission a reconciled lane, disable its timer first, wait for the current reconciliation to finish, then drain the provider in Logos and check for zero inflight requests. Inspect the UID against the local state record before explicitly deleting its pod with `kubectl delete pod logos-snapshot-lane --wait=true` using the same context and namespace. Archive the state record when retiring this configuration. To start a new configuration, supply a new state file and the matching capture and calibration.

When retiring the capture, delete the namespaced PodSnapshot named in the receipt. Artifact cleanup follows the snapshot store's retention configuration. If capture terminated before writing the receipt, inspect the run-labeled objects before cleaning them up. Keep persistent state and cache claims according to your site's retention policy.

For separate cold/restore/wake measurements, use the [startup benchmark](../../../benchmarks/nvidia_startup/README.md). Run operator contract tests locally with `python3 -m unittest discover -s logos-workernode/deploy/snapshot -v`.
