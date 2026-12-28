---
title: Worker Nodes
---

# Worker Nodes

A worker node runs local vLLM models. It opens an outbound connection to the
Logos orchestrator over a secure WebSocket. It does not need an inbound
firewall rule or its own TLS certificate.

Use the [worker key procedure](../roles/logos-admin.md#provision-a-worker-key) to provision a worker from the web application.
For the root-only API enrollment procedure, follow these steps.

1. Register the provider with the Logos API.
2. Save the `provider_id` and the `shared_key` of the provider.
3. On the worker host, go to the worker directory. In a repository checkout,
   run `cd logos-workernode`.
4. Set `LOGOS_URL` and `LOGOS_API_KEY` in the `.env` file of the worker.
5. List the hardware in `config.yml`. The worker imports the models in
   `config.yml` into Logos on the first start. Do not put credentials in
   `config.yml`.
6. In the same directory, start the worker with `docker compose up -d`.
7. Make sure that `http://localhost:80/` returns the service information of
   the worker.
8. Check the provider status in the Logos UI.

The worker fetches its calibrated model profiles from Logos before it starts
any lane, so it waits — logging `Waiting for model profiles from Logos` —
until the orchestrator is reachable.

## Where each setting lives

Logos stores most of the configuration of a worker. On the first start, the
worker imports the models and the node settings of `config.yml` into Logos
one time. After that, Logos holds these values. The worker ignores a different
value in `config.yml`.

| Setting | Where it lives |
|---------|----------------|
| Models a worker serves and their per-model settings (`logos.capabilities_models`, `engines.vllm.model_overrides`) | Logos. Edit them in the model editor of the worker. |
| `engines.vllm.global_extra_args`, `worker.gpu_devices`, `worker.auto_reboot_on_stuck_gpu`, `worker.gpu_poll_interval`, `worker.gpu_performance_score`, `worker.prefetch_missing_models`, `engines.vllm.disable_sleep_mode`, `nccl_p2p_available`, `nccl_debug`, `nccl_debug_subsys`, `flashinfer_loglevel`, `allowed_media_domains`, `sharded_checkpoint_*`, `logos.heartbeat_interval_seconds`, `logos.reconnect_backoff_seconds`, `logos.status_refresh_interval_seconds`, `logos.vllm_metrics_interval_seconds` | Logos. Edit them under node settings. `gpu_performance_score` applies at once. `prefetch_missing_models` applies to the next model that is added. The engine values apply to the next lane start, except `allowed_media_domains`. All others apply after the next worker start. |
| Calibrated model profiles | Logos. The worker stores none. |
| `LOGOS_URL`, `LOGOS_API_KEY`, `LOGOS_ALLOW_INSECURE_HTTP` | `.env` on the host. |
| `worker.port`, `worker.tls_*`, `worker.name`, `worker.models_path`, `worker.cache_path`, `worker.reboot_sentinel_path`, `worker.lane_port_start`, `worker.lane_port_end`, `worker.max_lanes` | `config.yml` on the host. The worker needs them before it contacts Logos, or they describe the host. |
| `static_lanes`, `lanes` | `config.yml` on the host. They stay local on purpose. |
| `engines.metal.vllm_binary`, `engines.metal.metal_python`, `engines.vllm.metrics_path`, `engines.vllm.metrics_timeout_seconds`, `engines.vllm.flashinfer_logdest` | `config.yml` on the host. They are paths and technical values of the host. |
| `engines.metal.env_overrides` | `config.yml` on the host. It sets any environment variable for every Metal lane, so it stays with the owner of the host. |
| `model_profile_overrides`, `engines.metal` tuning (`memory_fraction`, `use_paged_attention`, `multimodal_mode`) | `config.yml` on the host for now. They are candidates to move into Logos. |

By default, the production Compose file pulls the worker image
`${REGISTRY}/logos-workernode-vllm` from public GHCR at
`ghcr.io/logososs`. No login is necessary. Set `IMAGE_TAG` in the worker's
`.env` to select a published version or PR build. The default is `latest`.
Set `REGISTRY` only if you publish your own images elsewhere.

The optional node manager can replace the worker container for you. It checks
the new container. If the new container does not become healthy, the node
manager starts the previous version again. For the steps, see
[Update a worker node with the node manager](../deployment.md#update-a-worker-node-with-the-node-manager).

The node manager can also drain the worker before it replaces the container.
The requests that run on the worker then finish. For the steps, see
[Drain a worker node during an update](../deployment.md#drain-a-worker-node-during-an-update).

To run an image that you built yourself, build it from the worker directory.
The worker directory is the build context. Put the values in the `.env` file
of the worker. Also export the values in the shell, because the Docker CLI
does not read `.env`:

```bash
export REGISTRY=<your-registry> IMAGE_TAG=<tag>
docker build -t "$REGISTRY/logos-workernode-vllm:$IMAGE_TAG" .
```

[The detailed worker setup](https://github.com/LogosOSS/Logos/blob/main/logos-orchestrator/docs/node-provider-setup.md)
describes registration requests, lane configuration, and troubleshooting.
Apple Silicon nodes use the native MLX setup.
[`logos-workernode/MACOS.md`](https://github.com/LogosOSS/Logos/blob/main/logos-workernode/MACOS.md)
describes this setup.
