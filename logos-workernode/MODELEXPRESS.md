# ModelExpress on NVIDIA workers

A second awake replica can fetch a pinned model's weights from the first replica over NIXL/UCX. Plan for **two compatible GPU slots**, one for the source that stays awake and one for the starting receiver. The first replica reads the model from its local Hugging Face cache and publishes its tensors. The feature applies to explicitly allowlisted, single-GPU vLLM lanes. Calibration, multi-GPU and MLX lanes keep their existing load paths. There is no change to default capacity planning or tuning.

## Deploy the optional worker

ModelExpress selects how vLLM loads weights. Its workers use the regular Logos serving configuration, including the operator's media-domain policy. To select the Rust HTTP server for a dedicated text-generation lane, use the [Snapshot deployment](deploy/snapshot/README.md).

Use two Linux NVIDIA workers on a trusted RDMA fabric, with the same GPU model, driver-compatible CUDA environment and exact worker image. Preload the same Hugging Face checkpoint and tokenizer into the usual model cache on both. Provide a ModelExpress 0.8.0 gRPC server configured with supported persistent metadata storage, reachable from both workers. The server and peer gRPC/NIXL listeners expose model metadata and registered memory. Restrict connectivity to participating workers on the private network. [Upstream server deployment](https://github.com/ai-dynamo/modelexpress/tree/v0.8.0/helm) · [Peer publication and advertised endpoints](https://github.com/ai-dynamo/modelexpress/blob/v0.8.0/modelexpress_client/python/modelexpress/metadata/publish.py)

Builds use Docker target `worker-modelexpress`. Its version- and hash-locked overlay installs ModelExpress 0.8.0 and NIXL CUDA 13 1.5.2 in the serving interpreter. Select the published `ghcr.io/logososs/logos-workernode-modelexpress` digest. Use the same architecture and digest on each participating worker. To inspect the digest of a published release tag, run `docker buildx imagetools inspect ghcr.io/logososs/logos-workernode-modelexpress:<release-tag>`. [Optional inputs](requirements-modelexpress.txt) · [Resolved overlay](requirements-modelexpress.lock)

In the deployment's `.env`, set the verified digest, **this host's private IPv4 address** and the RDMA port that UCX can use inside the container. For example, a test deployment could use the following values. Replace the digest with the published SHA-256, and the documentation address and device with the site's actual values.

```dotenv
LOGOS_MODEL_EXPRESS_IMAGE_DIGEST=sha256:<64-lowercase-hex-digits>
MX_WORKER_HOST=192.0.2.10
MX_UCX_NET_DEVICES=mlx5_0:1
MX_PEER_PORT_RANGE=22000-22127
```

Add the model to the worker's existing `config.yml`. Use a full immutable Hugging Face commit in both places. If the deployment specifies tokenizer or remote-code revisions, use the same commit for those as well. Use only revision flags in the combined global and per-lane extra arguments, and leave the lane’s model environment overrides empty. Additional CLI options and environment overrides select the ordinary loader. Typed settings such as dtype and quantization remain available. This pin applies equally to local loads.

```yaml
engines:
  vllm:
    model_express_server: metadata.example.internal:8001
    model_express_port_start: 22000
    model_express_models:
      example/model: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
    model_overrides:
      example/model:
        extra_args: ["--revision", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"]
        enable_sleep_mode: false
```

From the worker deployment directory, render the merged manifests and start the worker on each host.

```bash
docker compose -f docker-compose.yml -f docker-compose.modelexpress.yml config --quiet
docker compose -f docker-compose.yml -f docker-compose.modelexpress.yml up -d logos-workernode
```

The overlay passes through the RDMA device nodes, enables locked memory, and publishes two TCP ports for each reserved engine lane. With the default 64 lane ports (11436–11499), reserve peer ports 22000–22127 on every host and allow them **between the peer addresses in both directions**. Each lane uses `model_express_port_start + 2 × (lane_port − lane_port_start)` for the NIXL metadata listener and the next port for peer gRPC. Both advertise `MX_WORKER_HOST`. The bridge overlay binds each host port to the same container port at this explicit private address. It also requires a working GPU-direct UCX path between the RDMA interfaces of both containers. If a site uses an isolated fabric network namespace, attach the worker to it with a routable fabric address and grant the same scoped access. Allow the central metadata service port from participating workers. Match `MX_PEER_PORT_RANGE` to the configured start and lane count if either changes. Reserve this range from unrelated processes and from any second worker sharing the same address. An occupied pair makes the lane use the local loader.

## Loader and lifecycle

Before starting an eligible lane, the worker probes the serving interpreter on the assigned CUDA device. It checks the fixed package versions, native vLLM loader and the named RDMA port's ACTIVE state in Linux sysfs. Both the probe and the engine pin UCX to the same HCA and `rc,cuda_copy`; RC uses verbs for cross-host data and CUDA copy handles device memory locally. The IB transport requires GPUDirect RDMA support (`UCX_IB_GPU_DIRECT_RDMA=y`) from the driver, via peer memory or DMA-BUF. A short-lived NIXL agent registers a 4 KiB CUDA tensor with UCX, serializes its metadata locally and deregisters the tensor. It never publishes that address. The worker repeats this check before each peer start and rejects native reports of missing CUDA, IB or the selected UCX resources even if the Python API advertises VRAM. A negative transport report during engine startup also triggers a native restart. [NIXL registration API](https://github.com/ai-dynamo/nixl/blob/v1.5.2/src/api/python/_api.py) · [NIXL transport diagnostics](https://github.com/ai-dynamo/nixl/blob/v1.5.2/src/plugins/ucx/ucx_utils.cpp) · [UCX transport selection](https://openucx.readthedocs.io/en/master/faq.html#which-transports-does-ucx-use) The required ModelExpress topology domain combines the deployed image digest, GPU model and compute capability, vLLM, PyTorch and CUDA build details. ModelExpress's canonical source identity additionally checks model name, immutable revision, dtype, quantization and parallel layout. A receiver must match both. [Upstream identity](https://github.com/ai-dynamo/modelexpress/blob/v0.8.0/modelexpress_client/python/modelexpress/engines/vllm/adapter.py) · [Server-side identity key](https://github.com/ai-dynamo/modelexpress/blob/v0.8.0/modelexpress_server/src/p2p/source_identity.rs) · [Required topology enforcement](https://github.com/ai-dynamo/modelexpress/blob/v0.8.0/modelexpress_client/python/modelexpress/topology.py)

vLLM 0.34.0 lacks the native ModelExpress wrapper's sleep, wake and reload lifecycle hooks. Sleep-enabled lanes on that image use the ordinary loader. The worker checks the installed loader for all three hooks before enabling peer loading on a sleep-enabled lane. The vLLM build pinned for ordinary workers at commit `c427d05c3` supplies these hooks so ModelExpress can withdraw the source before vLLM releases memory and re-register it after reload. Keep a nonsleeping seed available throughout a transfer. The worker's ordinary eviction and stop policies still apply. The snapshot and peer-transfer paths have independent lifecycles. [vLLM 0.34.0 native loader](https://github.com/vllm-project/vllm/blob/v0.34.0/vllm/model_executor/model_loader/modelexpress_loader.py) · [Pinned worker loader](https://github.com/vllm-project/vllm/blob/c427d05c3/vllm/model_executor/model_loader/modelexpress_loader.py)

Missing optional capabilities select the local loader. If there is no reachable, compatible source, ModelExpress can fall back to local weights. If the accelerated engine fails to start or does not complete a one-token readiness request, the worker retries the native load. A ready local replica may seed a later receiver. A lane reports `model_express_peer_verified: true` only after the main model logged a nonempty transfer and completed the same load without a subsequent strategy fallback. A reported transfer establishes peer loading; use UCX transport diagnostics and fabric counters when measuring physical link utilization. [Upstream fallback chain](https://github.com/ai-dynamo/modelexpress/blob/v0.8.0/modelexpress_client/python/modelexpress/load_strategy/__init__.py) · [NVIDIA startup comparison](../benchmarks/nvidia_startup/README.md)
