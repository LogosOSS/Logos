# Older dedicated worker deployers also start the Go model relays from the pinned runner image.
FROM golang:1.26.11-alpine@sha256:ecb67f987aa1a57794c91d19ade7ae0209f2f0f5496aaef9e6ae85ddf92d02ab AS model-relay
WORKDIR /src
COPY logos-agent/model-relay/go.mod logos-agent/model-relay/*.go ./
RUN CGO_ENABLED=0 go build -mod=readonly -trimpath -o /model-relay .
COPY logos-agent/model-relay/cmd/agent-health ./cmd/agent-health
RUN CGO_ENABLED=0 go build -mod=readonly -trimpath -o /agent-health ./cmd/agent-health

FROM golang:1.26.11-alpine@sha256:ecb67f987aa1a57794c91d19ade7ae0209f2f0f5496aaef9e6ae85ddf92d02ab AS core-build
WORKDIR /src
COPY logos-agent/go/go.mod logos-agent/go/go.sum ./
RUN go mod download
COPY logos-agent/go/*.go ./
COPY logos-agent/go/api_docs ./api_docs
COPY logos-agent/go/capacity ./capacity
COPY logos-agent/go/prompts ./prompts
RUN CGO_ENABLED=0 go build -mod=readonly -trimpath -o /agent-api .

# The worker is also copied to the aggregate image pinned by dedicated deployments.
FROM golang:1.26.11-alpine@sha256:ecb67f987aa1a57794c91d19ade7ae0209f2f0f5496aaef9e6ae85ddf92d02ab AS worker-build
WORKDIR /src/worker
COPY logos-agent/worker/go.mod ./
COPY logos-agent/worker/cmd/worker ./cmd/worker
COPY logos-agent/go/go.mod ../go/go.mod
COPY logos-agent/go/capacity ../go/capacity
COPY logos-agent/go/prompts ../go/prompts
RUN CGO_ENABLED=0 go build -mod=readonly -trimpath -o /worker ./cmd/worker

FROM scratch AS go-worker
COPY --from=worker-build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=worker-build /worker /usr/local/bin/logos-agent-worker
COPY --from=model-relay /model-relay /usr/local/bin/logos-model-relay
COPY --from=model-relay /agent-health /usr/local/bin/logos-agent-health
HEALTHCHECK --interval=10s --timeout=3s --start-period=20s --retries=3 CMD ["/usr/local/bin/logos-agent-worker", "--healthcheck"]
ENTRYPOINT ["/usr/local/bin/logos-agent-worker"]

# ──────────────────────────────────────────────────────────
# Stage 1: Builder – resolve dependencies into a virtual env
# ──────────────────────────────────────────────────────────
FROM python:3.13-slim-trixie@sha256:168d3a5d10f2152f8e8d77b6843ac82c22a846cfefeef7afdf9aa630404e82a7 AS builder

WORKDIR /build

# apt installs exact versions from a fixed Debian archive snapshot, so every
# build gets the same packages; bump APT_SNAPSHOT, the pins and the base image
# digest together.
ARG APT_SNAPSHOT=20261123T000000Z
RUN sed -i -E \
      -e "s#https?://deb\.debian\.org/debian-security/?#https://snapshot.debian.org/archive/debian-security/${APT_SNAPSHOT}/#g" \
      -e "s#https?://deb\.debian\.org/debian/?#https://snapshot.debian.org/archive/debian/${APT_SNAPSHOT}/#g" \
      /etc/apt/sources.list.d/debian.sources \
  && ! grep -q deb.debian.org /etc/apt/sources.list.d/debian.sources

RUN apt-get -o Acquire::Check-Valid-Until=false -o Acquire::Retries=3 update \
  && apt-get install -y --no-install-recommends gcc=4:14.2.0-1 build-essential=12.12 \
  && rm -rf /var/lib/apt/lists/*

# Pinned like the orchestrator's build, so a uv release cannot change what
# lands in the image without an explicit bump here.
COPY --from=ghcr.io/astral-sh/uv:0.13.9 /uv /usr/local/bin/uv

RUN uv venv /opt/venv
ENV VIRTUAL_ENV=/opt/venv
ENV PATH="/opt/venv/bin:$PATH"
# `uv sync` manages a project environment; point it at the venv above.
ENV UV_PROJECT_ENVIRONMENT=/opt/venv

# Dedicated-worker deployments can invoke the explicit Python commands in /srv.
# Their dependencies come from the same lock as the reference worker.
COPY logos-agent/pyproject.toml logos-agent/uv.lock ./
RUN --mount=type=cache,target=/root/.cache/uv \
    uv sync --locked --no-dev --no-install-project

# ──────────────────────────────────────────────────────────
# Stage 2: Runtime
# ──────────────────────────────────────────────────────────
FROM python:3.13-slim
COPY --from=core-build /agent-api /usr/local/bin/logos-agent-api
COPY --from=worker-build /worker /usr/local/bin/logos-agent-worker
COPY --from=model-relay /model-relay /usr/local/bin/logos-model-relay
COPY --from=model-relay /agent-health /usr/local/bin/logos-agent-health

ENV VIRTUAL_ENV=/opt/venv \
    PATH="/opt/venv/bin:$PATH" \
    PYTHONUNBUFFERED=1 \
    PYTHONDONTWRITEBYTECODE=1

COPY --from=builder /opt/venv /opt/venv

WORKDIR /srv
COPY logos-agent/app ./app
COPY logos-agent/go/prompts ./go/prompts

# Worker deployments override CMD to select the supervisor, relay or egress listener.
EXPOSE 8082

HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
  CMD ["/usr/local/bin/logos-agent-health", "core"]

CMD ["/usr/local/bin/logos-agent-api"]
