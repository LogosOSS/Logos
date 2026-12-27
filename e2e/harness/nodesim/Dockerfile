# Simulated worker node: the release Go worker with simulated hardware.
#
# The production image is a CUDA base with vLLM compiled in — several GB, and it
# needs an NVIDIA container runtime to start. This image swaps that bottom layer
# for the GPU simulator: same worker code, same config handling, same bridge
# protocol, but `nvidia-smi` and `vllm` on PATH are the shims from
# harness/gpusim/bin.
#
# That keeps the whole inter-node tier runnable on an ordinary CI runner, and
# keeps the thing being tested honest — no worker module is stubbed or patched.
#
# Build context is the `logos/` directory:
#   docker build -f e2e/harness/nodesim/Dockerfile logos/

FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS control-build
ARG TARGETOS TARGETARCH
ARG WORKER_COVERAGE=false
WORKDIR /src
COPY logos-workernode/control/go.mod logos-workernode/control/go.sum ./
RUN go mod download
COPY logos-workernode/control/ ./
RUN set -eu; \
    case "$WORKER_COVERAGE" in true) set -- -cover -covermode=atomic;; false) set --;; *) exit 2;; esac; \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -mod=readonly -trimpath "$@" \
    -ldflags="-s -w -X logos.local/worker/device.memInfoPath=/app/data/sim-meminfo" -o /worker .

FROM python:3.13-slim-trixie@sha256:8ecf205d1da0963036b80808e1d91b2a92c6eb305ecf9e663b5b4934e33d0f1f

WORKDIR /app

ENV PYTHONUNBUFFERED=1 \
    PIP_DISABLE_PIP_VERSION_CHECK=1

# procps/psmisc: the worker walks the process tree (pgrep) when accounting for
# host RAM across vLLM TP workers, and the watchdog's diagnostics dump shells
# out for system state. Leaving them out would test failure paths nobody asked
# about.
# System packages come from the current Debian archive without version pins:
# Debian drops superseded versions from its archive, so exact pins only resolve
# through snapshot.debian.org, and snapshot services failed builds for hours.
# The base image stays pinned by digest; apt verifies the archive's signatures.
RUN apt-get -o Acquire::Retries=3 -o APT::Update::Error-Mode=any update \
  && apt-get install -y --no-install-recommends \
       procps psmisc curl \
  && rm -rf /var/lib/apt/lists/*

COPY --from=ghcr.io/astral-sh/uv:0.13.9 /uv /usr/local/bin/uv

# The worker's standalone lock: exact versions with hashes, without vLLM and
# its CUDA stack (the simulator provides the `vllm` binary, and the real one
# would pull ~5 GB of wheels that no simulated lane ever loads).
COPY logos-workernode/requirements-standalone.lock /tmp/requirements.lock
RUN uv pip install --system --no-cache --no-deps --require-hashes -r /tmp/requirements.lock \
 && uv pip check --system \
 && rm /tmp/requirements.lock

COPY --from=control-build /worker /usr/local/bin/logos-worker
# Only vLLM helpers belong in the Linux image. The simulator peer also validates status models.
COPY logos-workernode/logos_worker_node/__init__.py \
     logos-workernode/logos_worker_node/_sharded_convert.py \
     logos-workernode/logos_worker_node/calibration.py \
     logos-workernode/logos_worker_node/flashinfer_cache.py \
     logos-workernode/logos_worker_node/flashinfer_warmup.py \
     logos-workernode/logos_worker_node/gpu_slice.py \
     logos-workernode/logos_worker_node/host_ram.py \
     logos-workernode/logos_worker_node/node_health.py \
     logos-workernode/logos_worker_node/vllm_compat.py \
     logos-workernode/logos_worker_node/vllm_launch.py \
     logos-workernode/logos_worker_node/vllm_probe.py \
     logos-workernode/logos_worker_node/models.py /app/logos_worker_node/
COPY logos-workernode/logos_worker_node/fixtures/ /app/logos_worker_node/fixtures/
COPY e2e/harness/ /app/harness/
RUN ln -s /app/harness/gpusim/bin/nvidia-smi /usr/bin/nvidia-smi

# The shims resolve their own imports relative to this layout, so `harness` must
# sit where `parents[3]` from harness/gpusim/bin/<tool> lands.
ENV PATH="/app/harness/gpusim/bin:${PATH}" \
    PYTHONPATH=/app \
    LOGOS_GPUSIM_STATE=/app/state/gpusim.json \
    LOGOS_GPUSIM_VLLM_SCRIPT=/app/state/vllm_script.json \
    LOGOS_WORKER_NODE_CONFIG=/app/config.yml \
    LOGOS_STATE_DIR=/app/data

COPY e2e/harness/nodesim/entrypoint.py /app/entrypoint.py

EXPOSE 80
CMD ["python", "/app/entrypoint.py"]
