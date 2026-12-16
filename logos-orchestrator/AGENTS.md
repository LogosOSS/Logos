# AGENTS.md — logos-orchestrator

The release container runs the Go HTTP and gRPC server in `go/`. The `go/inference`, `go/worker`, and `go/nightly` packages handle routing, GPU worker connections and operator benchmarks. PostgreSQL schema changes belong in `logos-webservice`. GuideLLM runs as a child process for benchmarks.

Run `go test -race ./...` from `go/`. Set `LOGOS_ORCHESTRATOR_TEST_DSN` to a disposable migrated PostgreSQL database to include integration tests. Build the production image from the repository root with `docker build -f logos-orchestrator/Dockerfile .`.

## Components

- HTTP startup and configuration live in `go/main.go`. Use the owning package for handlers and tests.
- Keep the gRPC contract and its generated bindings together in `go/grpcapi/wire`.
- `go/identity` authenticates public keys and signed service callers. Apply effective deployment grants to all routing and reuse paths.
- Keep the model files and ONNX Runtime under `LOGOS_ENCODER_DIR`. `go/embeddings/fetch_runtime.py` is a build tool.
- For release comparisons, build the previous Python images from the revision pinned in the benchmark workflow. Keep instrumented smoke runs separate from timed runs.

## Request flow

```text
Request → Auth → Log
  ├── PROXY MODE (body has "model"): → Verify access → Schedule (that model only) → Resolve → Execute
  └── RESOURCE MODE (no "model"):    → Classify → Schedule → Resolve → Execute
→ Log Response (tokens, provider, classifications, scheduling stats)
```

PROXY mode is not a scheduler bypass: it only skips classification (Laura). Privacy filtering, policy thresholds, ETTFT scoring across the model's deployments, queueing and the capacity planner still run.

`log_entry` rows are inserted at request arrival and updated later with routing, lifecycle timestamps, status, usage, and settled cost.

## Running

Start the stack with `docker compose -f docker-compose.dev.yaml up --build` from the repository root.
Run `./run_tests.sh` from this directory. The PostgreSQL contract tests require a disposable migrated fixture and the release encoder.
Check both HTTP and streaming contracts when changing a protocol. The CI job for native inference exercises these with simulated GPUs.
Use `logos-orchestrator seed-answers --help` for the answer importer.

## Testing a deployed API key with curl

Traefik handles TLS on port 8080 at `https://logos.aet.cit.tum.de:8080`:

```bash
curl -X POST https://logos.aet.cit.tum.de:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: <logos-api-key>" \
  -d '{"model": "<model-name>", "messages": [{"role": "user", "content": "Hello"}]}'
```

Use `/v1/...` paths — the `/openai/` prefix is a separate proxy route, not a path prefix for the OpenAI-compatible API.
