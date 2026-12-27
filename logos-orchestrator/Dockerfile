# ──────────────────────────────────────────────────────────
# Stage 1: Builder – compile wheels and install dependencies
# ──────────────────────────────────────────────────────────
FROM python:3.13-slim-trixie@sha256:168d3a5d10f2152f8e8d77b6843ac82c22a846cfefeef7afdf9aa630404e82a7 AS builder

WORKDIR /build/logos/logos-orchestrator

# System packages come from the current Debian archive without version pins:
# Debian drops superseded versions from its archive, so exact pins only resolve
# through snapshot.debian.org, and snapshot services failed builds for hours.
# The base image stays pinned by digest; apt verifies the archive's signatures.
# Install system packages needed for compiling C-extension wheels
RUN apt-get -o Acquire::Retries=3 -o APT::Update::Error-Mode=any update \
  && apt-get install -y --no-install-recommends \
       gcc build-essential \
       rustc cargo \
  && rm -rf /var/lib/apt/lists/*

# Install uv – a drop-in pip replacement written in Rust (10-100× faster)
# Pinned to a specific version to mitigate supply-chain risk (update explicitly)
COPY --from=ghcr.io/astral-sh/uv:0.13.9 /uv /usr/local/bin/uv

# Create an isolated virtual-env that we will copy into the runtime image
RUN uv venv /opt/venv
ENV VIRTUAL_ENV=/opt/venv
ENV PATH="/opt/venv/bin:$PATH"
# `uv sync` manages a project environment; point it at the venv above rather
# than letting it create .venv next to the project.
ENV UV_PROJECT_ENVIRONMENT=/opt/venv

# ── Dependency layer (cached unless pyproject.toml or uv.lock changes) ──
COPY logos-orchestrator/pyproject.toml logos-orchestrator/uv.lock ./

# Create a minimal package stub so the poetry-core build backend can
# resolve metadata without needing the real source tree.
RUN mkdir -p src/logos && echo '__version__ = "0.1.0"' > src/logos/__init__.py \
 && touch README.md

# Install all dependencies with uv (replaces poetry install ~436 s → ~30-60 s)
#
# `uv sync --locked` installs exactly what uv.lock pins and fails if the lock
# has drifted from pyproject.toml, so the image can no longer quietly resolve
# a different dependency set than the one that was reviewed and tested.
# --no-install-project: only the dependencies belong in this cached layer; the
# service's own source is copied into the runtime stage and imported via
# PYTHONPATH, so there is nothing to install for it here.
# sentence-transformers pulls in torch as a transitive dep; this container has
# no GPU (see docker-compose.yaml — no device reservation for this service),
# so pull the CPU-only build instead of PyPI's default CUDA wheels (which drag
# in ~15 nvidia-cu12 packages and blow the install up from ~1 min to ~8 min).
# torch is pinned to PyTorch's CPU-only wheel index via tool.uv.sources + an
# explicit index in pyproject.toml, so no extra install-time flags are needed
# here to steer it away from PyPI's default CUDA build.
RUN --mount=type=cache,target=/root/.cache/uv \
    uv sync --locked --no-install-project --compile-bytecode

# The classifier's sentence-embedding model, baked into the image so the
# orchestrator never downloads it at runtime: it loads from this directory
# without network access (logos.classification.embedding_model). The same
# revision as the gateway's answer encoder, fetched file by file over plain
# HTTPS and checked against fixed digests. Only the files SentenceTransformer
# reads, plus the model card and its license (no ONNX, OpenVINO, TensorFlow or
# pickled PyTorch variants).
FROM scratch AS classifier-model
ADD --checksum=sha256:84e40c8e006c9b1d6c122e02cba9b02458120b5fb0c87b746c41e0207cf642cf --chmod=0444 https://huggingface.co/sentence-transformers/all-MiniLM-L6-v2/resolve/1110a243fdf4706b3f48f1d95db1a4f5529b4d41/modules.json /model/modules.json
ADD --checksum=sha256:fc1993fde0a95c24ec6c022539d41cf6e2f7c9721e5415d6fb6897472a9cd4b7 --chmod=0444 https://huggingface.co/sentence-transformers/all-MiniLM-L6-v2/resolve/1110a243fdf4706b3f48f1d95db1a4f5529b4d41/sentence_bert_config.json /model/sentence_bert_config.json
ADD --checksum=sha256:061ca9d39661d6c6d6de5ba27f79a1cd5770ea247f8d46412a68a498dc5ac9f3 --chmod=0444 https://huggingface.co/sentence-transformers/all-MiniLM-L6-v2/resolve/1110a243fdf4706b3f48f1d95db1a4f5529b4d41/config_sentence_transformers.json /model/config_sentence_transformers.json
ADD --checksum=sha256:953f9c0d463486b10a6871cc2fd59f223b2c70184f49815e7efbcab5d8908b41 --chmod=0444 https://huggingface.co/sentence-transformers/all-MiniLM-L6-v2/resolve/1110a243fdf4706b3f48f1d95db1a4f5529b4d41/config.json /model/config.json
ADD --checksum=sha256:4be450dde3b0273bb9787637cfbd28fe04a7ba6ab9d36ac48e92b11e350ffc23 --chmod=0444 https://huggingface.co/sentence-transformers/all-MiniLM-L6-v2/resolve/1110a243fdf4706b3f48f1d95db1a4f5529b4d41/1_Pooling/config.json /model/1_Pooling/config.json
ADD --checksum=sha256:be50c3628f2bf5bb5e3a7f17b1f74611b2561a3a27eeab05e5aa30f411572037 --chmod=0444 https://huggingface.co/sentence-transformers/all-MiniLM-L6-v2/resolve/1110a243fdf4706b3f48f1d95db1a4f5529b4d41/tokenizer.json /model/tokenizer.json
ADD --checksum=sha256:acb92769e8195aabd29b7b2137a9e6d6e25c476a4f15aa4355c233426c61576b --chmod=0444 https://huggingface.co/sentence-transformers/all-MiniLM-L6-v2/resolve/1110a243fdf4706b3f48f1d95db1a4f5529b4d41/tokenizer_config.json /model/tokenizer_config.json
ADD --checksum=sha256:303df45a03609e4ead04bc3dc1536d0ab19b5358db685b6f3da123d05ec200e3 --chmod=0444 https://huggingface.co/sentence-transformers/all-MiniLM-L6-v2/resolve/1110a243fdf4706b3f48f1d95db1a4f5529b4d41/special_tokens_map.json /model/special_tokens_map.json
ADD --checksum=sha256:07eced375cec144d27c900241f3e339478dec958f92fddbc551f295c992038a3 --chmod=0444 https://huggingface.co/sentence-transformers/all-MiniLM-L6-v2/resolve/1110a243fdf4706b3f48f1d95db1a4f5529b4d41/vocab.txt /model/vocab.txt
ADD --checksum=sha256:53aa51172d142c89d9012cce15ae4d6cc0ca6895895114379cacb4fab128d9db --chmod=0444 https://huggingface.co/sentence-transformers/all-MiniLM-L6-v2/resolve/1110a243fdf4706b3f48f1d95db1a4f5529b4d41/model.safetensors /model/model.safetensors
ADD --checksum=sha256:dcd602d2fd35c203a247304a06fec6654a12f7941b739f9221a064fe8dc3b7f0 --chmod=0444 https://huggingface.co/sentence-transformers/all-MiniLM-L6-v2/resolve/1110a243fdf4706b3f48f1d95db1a4f5529b4d41/README.md /model/README.md
COPY logos-gateway/licenses/Apache-2.0.txt /model/LICENSE

# ──────────────────────────────────────────────────────────
# Stage 2: Runtime – slim image without compilers or build tools
# ──────────────────────────────────────────────────────────
FROM python:3.13-slim-trixie@sha256:168d3a5d10f2152f8e8d77b6843ac82c22a846cfefeef7afdf9aa630404e82a7 AS runtime

WORKDIR /app

ENV PYTHONUNBUFFERED=1
ENV PYTHONPATH=/app/src
ENV VIRTUAL_ENV=/opt/venv
ENV PATH="/opt/venv/bin:$PATH"

# System packages come from the current Debian archive without version pins:
# Debian drops superseded versions from its archive, so exact pins only resolve
# through snapshot.debian.org, and snapshot services failed builds for hours.
# The base image stays pinned by digest; apt verifies the archive's signatures.
# Only install runtime system dependencies (curl for health-checks)
RUN apt-get -o Acquire::Retries=3 -o APT::Update::Error-Mode=any update \
  && apt-get install -y --no-install-recommends curl \
  && rm -rf /var/lib/apt/lists/*

# Copy the pre-built virtual-env from the builder stage
COPY --from=builder /opt/venv /opt/venv

# The classifier's embedding model, read-only for the runtime user. The ADDs
# above set the file modes; the directories they create need search access.
COPY --from=classifier-model /model /usr/share/logos/all-MiniLM-L6-v2
RUN find /usr/share/logos/all-MiniLM-L6-v2 -type d -exec chmod 0755 {} +
ENV LOGOS_CLASSIFIER_MODEL_DIR=/usr/share/logos/all-MiniLM-L6-v2

# Copy source code
COPY logos-orchestrator/src/ ./src/

# Generate gRPC python code from proto(s)
RUN if [ -f src/grpclocal/model.proto ]; then \
      python -m grpc_tools.protoc -I src --python_out=src --grpc_python_out=src src/grpclocal/model.proto; \
    fi

# Copy other project files
COPY db/ ./logos/db/

# Compile application bytecode before switching to the runtime user.
RUN python -m compileall -q /app/src

# The classifier cache is relative to /app; model downloads use the user's home.
RUN groupadd --system --gid 10001 logos \
  && useradd --uid 10001 --gid logos --create-home --no-log-init logos \
  && chown logos:logos /app
ENV HOME=/home/logos
USER 10001:10001
RUN test -r /usr/share/logos/all-MiniLM-L6-v2/1_Pooling/config.json \
 && test -r /usr/share/logos/all-MiniLM-L6-v2/model.safetensors

ARG LOGOS_VERSION
ENV LOGOS_VERSION=$LOGOS_VERSION

EXPOSE 8080 50051

CMD ["uvicorn", "logos.main:app", "--host", "0.0.0.0", "--port", "8080", "--ws-ping-interval", "60", "--ws-ping-timeout", "60", "--ws-max-size", "268435456"]

FROM runtime AS e2e
# The E2E stack recreates the orchestrator between scenarios; with the Hub
# offline, nothing in it can wait on a download.
ENV HF_HUB_OFFLINE=1

FROM runtime AS production
