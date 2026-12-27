# LogosWorkerNode

LogosWorkerNode is the outbound worker for local inference in Logos.

It does four things:
- starts one lane process per configured model,
- keeps a websocket session open to Logos,
- reports runtime/device/lane status so Logos can schedule against warm/cold capacity,
- auto-calibrates model memory profiles (observed reservation, base residency, sleeping residual); Logos stores them centrally and hands them back on restart.

The Linux Docker image starts `/usr/local/bin/logos-worker` as PID 1. Its Go process owns lane scheduling, the WebSocket bridge, metrics and recovery. vLLM, CUDA kernel warmup and individual calibration measurements use the engine's Python environment. The macOS installation runs the native Metal worker described in [MACOS.md](MACOS.md). GPU-less before-and-after measurements and hardware limits are recorded in [the worker benchmark](../benchmarks/gpu_worker/README.md).

## Configuration split

| Source | What | Managed by |
|---|---|---|
| `.env` | Credentials (`LOGOS_URL`, `LOGOS_API_KEY`) | GitHub secrets/variables |
| `config.yml` | Hardware & tuning (capabilities, vLLM overrides, engine settings) | Ansible |
| `chat-templates/` | Custom Jinja chat templates (see below) | Ansible |
| `/app/data/` | Runtime state (lanes, model profiles) | Auto-managed (Docker volume) |

No overlap. Credentials never go in `config.yml`. Hardware config never goes in `.env`.

## Media access

Worker-served models accept embedded media by default: use base64 `data:` URLs
for images, videos and files, or base64 data for `input_audio`. Remote URLs and
local files are rejected by the bridge with an `invalid_media_url` 400 error;
streaming requests carry the same invalid-request error in the stream.

To permit HTTP(S) media from specific hosts, set this worker-wide policy in
`config.yml` and restart the worker and its lanes:

```yaml
engines:
  vllm:
    allowed_media_domains: [media.example.com, assets.example.com]
```

The default is `[]`. Entries are bare ASCII hostnames (punycode for international
names), matched exactly, ignoring hostname case; subdomains require separate
entries. Schemes, ports, paths, credentials and wildcards are not allowed in the
list. The bridge applies this policy to chat content and Responses input items,
including nested media references. Cloud-provider models are unaffected.

The worker passes the same allowlist to vLLM's `--allowed-media-domains`; with an
empty list it passes the reserved `logos-media-disabled.invalid` hostname to deny
remote media. Local media access remains disabled (`--allowed-local-media-path`
is never enabled), and media redirects are disabled with
`VLLM_MEDIA_URL_ALLOW_REDIRECTS=0` so allowed hosts cannot redirect outside the
list. Media access flags cannot be supplied through vLLM extra arguments.
See the [vLLM 0.33 serve options](https://docs.vllm.ai/en/v0.33.0/cli/serve/)
and [media redirect setting](https://docs.vllm.ai/en/v0.33.0/configuration/env_vars/).

## Custom chat templates

A model can be served with a chat template other than the one bundled with its
tokenizer. Templates live in a persistent, operator-managed directory —
`/opt/logos-workernode/chat-templates` on the host, bind-mounted read-only into
the container at the *same* absolute path, so config, logs and the vLLM command
line all name one path.

```yaml
engines:
  vllm:
    model_overrides:
      Qwen/Qwen3-8B:
        chat_template: qwen3-tools.jinja   # file name, not a path
```

The worker resolves the name against the template directory and passes the
absolute path to vLLM as `--chat-template`. Values escaping the directory
(`..`, absolute paths pointing elsewhere) are rejected, and a missing file
fails the lane spawn with an explicit error instead of silently reverting to
the model's built-in template.

Adding or editing a template needs no redeploy — a deployment replaces only the
compose file and the container — just drop the file on the host and restart the
lane. Set `LOGOS_CHAT_TEMPLATE_DIR` to relocate the directory (local dev, tests).

## Storage layout

The worker uses **one persistent volume** for everything that benefits from
surviving container restarts: model weights and four compilation/JIT caches.
All five hang off a single root, resolved at boot:

1. `LOGOS_WORKER_CACHE_ROOT` env var if set (operator/CI override, e.g. via
   `.env`).
2. otherwise `worker.cache_path` from `config.yml` (recommended config-file
   knob — see `config.example.yml`).
3. otherwise `worker.models_path` (default in `config.yml`:
   `/usr/share/logos/models`) — used because the standard
   `docker-compose.yml` already mounts that path as a volume. The source is
   resolved from `LOGOS_MODELS_MOUNT`, falling back to the `logos-models`
   named volume (see the mount comment in `docker-compose.yml`).

Layout under `<root>/`:

| Subpath | What | Set via | Why persistent |
|---|---|---|---|
| `.hf_cache/hub/models--*/blobs/` | HuggingFace model weights | `HF_HOME` | downloads happen once per model |
| `.cache/vllm/` | vLLM compilation artifacts | `VLLM_CACHE_ROOT` + `--compilation-config cache_dir` | torch.compile bytecode reuse |
| `.cache/torch_inductor/` | Torch inductor / FX graph cache | `TORCHINDUCTOR_CACHE_DIR` (+ `TORCHINDUCTOR_FX_GRAPH_CACHE=1`) | inductor lowering cache |
| `.cache/flashinfer/<version>/<sm>/cached_ops/*.so` | FlashInfer JIT kernels (per-`(head_dim, dtype)`) | `FLASHINFER_WORKSPACE_BASE` (parent of `.cache/flashinfer`) | first compile takes 30–60 s; reused thereafter |

**Default deployment** — leave both `LOGOS_WORKER_CACHE_ROOT` and
`worker.cache_path` unset; everything defaults to
`worker.models_path` and is preserved by the model volume in
`docker-compose.yml` (resolved from `LOGOS_MODELS_MOUNT`, else the `logos-models` named volume). This is the expected setup for ASE/Ansible deployments.

**Custom storage layout** — set `worker.cache_path: /var/cache/logos-worker`
(or any persistent path) in `config.yml` and mount that path as a Docker
volume. All four caches relocate together.

**Operator override** — set `LOGOS_WORKER_CACHE_ROOT=/some/path` in `.env`
to override `config.yml` for a particular host without editing the
config file.

**Per-cache override** — any of `HF_HOME`, `VLLM_CACHE_ROOT`,
`TORCHINDUCTOR_CACHE_DIR`, `FLASHINFER_WORKSPACE_BASE` can be set
individually to override just one cache (precedence is per-env-var > root).

### FlashInfer pre-warmup

The Linux worker warms the configured FlashInfer kernel shapes before starting its vLLM lanes. A full single-prefill and batch-prefill pass records the shared kernel objects it actually loaded from the persistent FlashInfer cache. On the next boot the helper checks their SHA-256 digests, the visible GPU and driver, CUDA compiler, package versions, warmup code and selected shapes. A verified hit logs `FlashInfer warmup cache hit` and skips the Torch import and CUDA initialization for this helper.

A missing or changed kernel, software or device configuration triggers the regular warmup. The image fingerprints the GPU package pins in its dependency lock at build time. The helper also checks installed runtime versions and the Torch build metadata. Two worker releases with identical warmup code, runtime and hardware reuse the same receipt. Partial warmups and runs without a verifiable persistent kernel produce no receipt. The per-cache `FLASHINFER_WORKSPACE_BASE` override takes precedence over the worker cache root. This optimization affects worker boot. A cold vLLM lane still starts its engine and loads its weights.

See the [NVIDIA startup benchmarks](../benchmarks/nvidia_startup/README.md) for a reproducible warmup comparison.

## Local ModelExpress weight loading on NVIDIA

Use the optional `worker-modelexpress` image to load a local safetensors checkpoint through ModelExpress 0.8.0 and InstantTensor. The regular Go worker still controls the lane. This path uses one GPU, the existing model cache and the Python vLLM API server. It needs no Kubernetes, ModelExpress server, peer, RDMA or additional listening port. Keep other workers and their model entries unchanged.

Build from the repository root on Linux x86-64. The final default target remains `production` and excludes the optional packages.

```sh
docker build --target worker-modelexpress --build-arg GIT_SHA="$(git rev-parse HEAD)" \
  -t "logos-worker-modelexpress:$(git rev-parse --short HEAD)" logos-workernode
```

Use the optional image only on the chosen worker. With the checkpoint already present, configure the managed model entry as below. Keep the revision pinned to the checkpoint in your cache. Leave ModelExpress server, metadata service and remote storage settings unset. Do not combine this loader with another load format, sharded conversion, or a global loader override.

```yaml
engines:
  vllm:
    model_overrides:
      Qwen/Qwen2.5-0.5B-Instruct:
        tensor_parallel_size: 1
        extra_args:
          - --revision=7ae557604adf67be50417f59c2c2f167def9a775
          - --load-format=modelexpress
        env_overrides:
          MX_INSTANT_TENSOR: "1"
          MX_P2P_METADATA: "0"
          MODEL_EXPRESS_LOG_LEVEL: "INFO"
```

Drain and unload the model before changing its loader. Run the normal calibration, then load it. The model's calibration key includes these options. Look for `Trying strategy: instant_tensor` followed by `InstantTensor weight loading complete`. ModelExpress may fall back to the native loader, so a healthy endpoint alone cannot confirm the strategy. Use the [paired comparison](../benchmarks/nvidia_startup/TEXT_SERVERS.md) to check startup through the first token with your storage and hardware. Keep the native loader if the end-to-end result is slower.

For rollback, remove the loader argument and MX environment overrides before returning to the regular image. Recalibrate and reload the model.

## Updating with the node manager
On a host with `COMPOSE_PROFILES=node-manager` in `.env`, the `logos-node-manager` service replaces the worker
container: it pulls the new image, starts the new container, checks that it comes up, and starts the previous version
again if it does not. Where it runs, nothing else should restart the worker. With `NODE_MANAGER_DRAIN_ENABLED=true` in
`.env`, it first asks the orchestrator to cordon the node and waits until the requests that run on it are done. It
uses `LOGOS_URL` and `LOGOS_API_KEY` for this. See
[../logos-node-manager/README.md](../logos-node-manager/README.md) for the commands, the checks and the limits.

## Local dev
1. Copy `.env.example` to `.env` and fill in connection credentials.
2. Edit `config.yml` for capabilities and engine settings.
3. Start the worker:
```bash
docker compose -f docker-compose.dev.yml up --build
```
4. Check health:
```bash
curl http://localhost:8444/health
```

## GPU worker
Use the production compose file when the host exposes NVIDIA runtime support:
```bash
docker compose up -d
```

vLLM requirement:
- Every lane runs vLLM and requires a working `nvidia-smi`.
- LogosWorkerNode blocks lane startup when `nvidia-smi` is unavailable or misconfigured.

## Docs
- Setup: [QUICKSTART.md](QUICKSTART.md)
- Lane operations: [LANES.md](LANES.md)
- Validation and test commands: [TESTING.md](TESTING.md)
- Benchmark scripts and API collections: `tools/`
- Research notes and benchmark outputs: `research/`

## Nightly benchmark support

Calibration has priority over benchmarks. The orchestrator admits at most one
calibration or benchmark across the cluster, including manual starts.
The worker exposes `get_calibration_status`; a live session remains active until
its task and cleanup finish. Upgrade workers together with the orchestrator.

The orchestrator selects and schedules nightly benchmarks. The worker does not
need a cron job or a local time window. Its runtime status advertises
`supports_benchmark_restart`; the activation API rejects workers without this
capability. Deploy the worker update with the orchestrator update.

Nightly tuning requires an existing, loaded and awake vLLM lane for the target
model. Another healthy worker must remain available for production. The
orchestrator reserves the selected worker and drains existing requests before
measurement. Normal planner actions and manual lane changes cannot alter the
reserved worker.

The `reconfigure_lane` command accepts `force_restart: true`. This restarts a
lane even when its settings are unchanged, for a stalled-run retry or final
restoration. Successful replies confirm `restarted: true`. The orchestrator
retains the original lane configuration in PostgreSQL and can recreate a lane
that disappeared during a failed restart.

If restoration fails, the worker remains reserved and further nightly plans
pause. Restore worker connectivity and resolve the reported lane error; the
scheduler then retries recovery. Disabling a schedule does not discard its
recovery journal or release a worker whose original configuration is not ready.

See the [automatic benchmark guide](../docs/admin/automatic-benchmarks.md)
for rotation, progress rules and deployment validation.
