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
5. List the models and the hardware in `config.yml`. Do not put credentials in
   `config.yml`.
6. In the same directory, start the worker with `docker compose up -d`.
7. Make sure that `http://localhost:80/` returns the service information of
   the worker.
8. Check the provider status in the Logos UI.

The worker fetches its calibrated model profiles from Logos before it starts
any lane, so it waits — logging `Waiting for model profiles from Logos` —
until the orchestrator is reachable.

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
