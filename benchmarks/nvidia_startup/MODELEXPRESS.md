# ModelExpress peer weight loading

The optional startup arm times a fresh vLLM process receiving model weights from a running replica over NIXL. Both replicas use one NVIDIA GPU (TP=1). Their UCX data transport uses reliable-connection verbs across hosts with GPUDirect RDMA enabled and CUDA copy for device memory; TCP remains available for control traffic. On a receiver, a negative UCX CUDA or RDMA diagnostic invalidates the sample even if the Python API advertises VRAM. A cross-host sample also requires putting the seed and receiver on distinct fabric-connected nodes. The receiver starts with the same model revision, local cache layout and engine arguments as the cold baseline. JIT artifact transfer is disabled so the comparison isolates weight loading. Logos' ordinary workers do not need ModelExpress.

## Prepare the client, metadata server and source

Use the **ModelExpress 0.8.0 client** in a digest-pinned vLLM image with native `--load-format modelexpress` support and working NIXL/UCX GPU transport. Use that same image digest and GPU model for the source and receiver. Both Pod manifests publish their routable Pod IP, and require a matching image digest and engine argument list in the pilot's ModelExpress topology domain. Allow TCP ports 5555 (NIXL metadata) and 6555 (peer gRPC) between those Pod IPs in both directions, plus access to the private RDMA fabric. Prefer the same vLLM build and cache contents for the cold and Snapshot runs as well, and pre-pull all images. The upstream example builds a client on vLLM 0.23.0. For a comparison with a different vLLM build, include the published `modelexpress==0.8.0` wheel in the image's version- and hash-locked dependency set. Run the checks below. The pilot imports the client only inside the optional engine image. [Release wheels](https://pypi.org/project/modelexpress/0.8.0/#files) · [Tagged upstream client Dockerfile](https://github.com/ai-dynamo/modelexpress/blob/v0.8.0/examples/p2p_transfer_k8s/client/vllm/Dockerfile) · [Native vLLM loader](https://github.com/vllm-project/vllm/blob/v0.34.0/vllm/model_executor/model_loader/modelexpress_loader.py)

Provide a reachable ModelExpress gRPC metadata server with a Redis or Kubernetes metadata backend. The upstream 0.8.0 Helm chart defaults to `nvcr.io/nvidia/ai-dynamo/modelexpress-server:0.8.0`. Supply its service DNS name and port as `MX_SERVER`, for example `modelexpress-server.pilot.svc:8001`. Seed and receiver need direct peer gRPC/NIXL connectivity in addition to this service. Use a second compatible RDMA-capable GPU, the pilot RuntimeClass and seccomp profile, and a source-accessible PVC preloaded with the same Hugging Face model/tokenizer revision. Copy the caches or use separate volumes when the PVC only mounts on one node at a time. [Release Helm chart](https://github.com/ai-dynamo/modelexpress/tree/v0.8.0/helm) · [Upstream client manifest](https://github.com/ai-dynamo/modelexpress/blob/v0.8.0/examples/p2p_transfer_k8s/client/vllm/vllm-single-node.yaml)

From this directory, render the peer source and create it in the pilot namespace. Supply the same repeated `--engine-arg` values on both sides. Set the site's RDMA extended resource (here `rdma/ib`) if the cluster exposes its fabric through a device plugin.

```bash
python3 model_express.py --namespace "$PILOT_NAMESPACE" --node "$SEED_NODE" \
  --image "$MX_CLIENT_IMAGE" --model "$MODEL" --revision "$REVISION" \
  --cache-claim "$SEED_CACHE_CLAIM" --server "$MX_SERVER" --rdma-resource rdma/ib \
  > modelexpress-seed.json
kubectl --context "$PILOT_CONTEXT" -n "$PILOT_NAMESPACE" create -f modelexpress-seed.json
kubectl --context "$PILOT_CONTEXT" -n "$PILOT_NAMESPACE" wait pod/modelexpress-seed \
  --for=condition=Ready --timeout=20m
```

Keep the seed awake while measuring, outside the capture/restore lifecycle. The seed can load from local weights on its first start and subsequently publish its registered tensors. Use a dedicated metadata service or scope for the pilot if other compatible peers could be discovered. Once done, delete the source Pod with `kubectl --context "$PILOT_CONTEXT" -n "$PILOT_NAMESPACE" delete pod modelexpress-seed`.

## Read the result

Append `--model-express-image "$MX_CLIENT_IMAGE" --model-express-server "$MX_SERVER" --rdma-resource rdma/ib` to the pilot command. The runner checks the actual client version, native vLLM loader and NIXL availability in the running receiver after timing. It accepts a peer result only after the receiver serves a one-token request and logs a completed main-model RDMA transfer. A successful response after a disk fallback fails verification. If the second or later sample falls back even though the seed is healthy, check the source logs. Upstream documents stale RDMA sources after reader teardown with UCX/InfiniBand. Restart the seed and repeat the invalid sample. [Upstream transfer and timing signals](https://github.com/ai-dynamo/modelexpress/blob/v0.8.0/modelexpress_client/python/modelexpress/load_strategy/rdma_strategy.py) · [Known limitations](https://github.com/ai-dynamo/modelexpress/tree/v0.8.0#known-limitations)
