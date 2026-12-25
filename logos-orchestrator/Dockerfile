FROM python:3.13-slim-trixie@sha256:168d3a5d10f2152f8e8d77b6843ac82c22a846cfefeef7afdf9aa630404e82a7 AS download
COPY logos-orchestrator/go/embeddings/fetch_runtime.py /fetch.py

FROM download AS native-library
ARG TARGETARCH
RUN python /fetch.py "$TARGETARCH"

FROM download AS graph
RUN python /fetch.py graph

FROM golang:1.26.11-bookworm@sha256:ea47ee45f1284d60f9cc09cb2c3bb4f508c256b640bd8bb30342ff13d1adcb52 AS build
# Build the isolated SQL correctness checks used by synthetic benchmark replays.
RUN apt-get -o Acquire::Retries=3 -o APT::Update::Error-Mode=any update \
 && apt-get install -y --no-install-recommends libsqlite3-dev \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /src/logos-orchestrator/go
COPY logos-gateway/go.mod logos-gateway/go.sum /src/logos-gateway/
COPY logos-orchestrator/go/go.mod logos-orchestrator/go/go.sum ./
RUN go mod download
COPY logos-gateway/answerreuse /src/logos-gateway/answerreuse
COPY logos-gateway/minilm /src/logos-gateway/minilm
COPY logos-gateway/credentials /src/logos-gateway/credentials
COPY logos-gateway/modelnames /src/logos-gateway/modelnames
COPY logos-gateway/billingcounts /src/logos-gateway/billingcounts
COPY logos-gateway/effort /src/logos-gateway/effort
COPY logos-orchestrator/go ./
COPY --from=graph /opt/encoder/ /opt/encoder/
COPY --from=native-library /opt/encoder/ /opt/encoder/
ENV LOGOS_ENCODER_DIR=/opt/encoder
RUN --mount=type=cache,target=/root/.cache/go-build go test -mod=readonly ./... && go build -mod=readonly -trimpath -o /orchestrator . \
    && go test -mod=readonly -c -o /benchmark-test ./nightly

# Only the third-party operator benchmark CLI needs the Python environment.
FROM download AS benchmark-tools
COPY --from=ghcr.io/astral-sh/uv:0.13.9 /uv /usr/local/bin/uv
WORKDIR /build
COPY logos-orchestrator/pyproject.toml logos-orchestrator/uv.lock ./
ENV UV_PROJECT_ENVIRONMENT=/opt/benchmark-cli
RUN --mount=type=cache,target=/root/.cache/uv uv sync --locked --only-group benchmark-cli --no-install-project

FROM python:3.13-slim-trixie@sha256:168d3a5d10f2152f8e8d77b6843ac82c22a846cfefeef7afdf9aa630404e82a7 AS native
ENV LOGOS_ENCODER_DIR=/opt/encoder
COPY --from=build /opt/encoder/ /opt/encoder/
COPY logos-gateway/licenses/Apache-2.0.txt /opt/encoder/LICENSE-model
COPY --from=build /orchestrator /usr/local/bin/logos-orchestrator
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
RUN groupadd --system --gid 10001 logos \
 && useradd --uid 10001 --gid logos --create-home --no-log-init logos
ENV HOME=/home/logos
WORKDIR /home/logos
USER 10001:10001
ARG LOGOS_VERSION
ENV LOGOS_VERSION=$LOGOS_VERSION
EXPOSE 8080 50051
ENTRYPOINT ["/usr/local/bin/logos-orchestrator"]

FROM native AS runtime
COPY --from=benchmark-tools /opt/benchmark-cli /opt/benchmark-cli
ENV PATH="/opt/benchmark-cli/bin:${PATH}"

# Exercise the installed CLI, offline, using the exact runtime filesystem and user.
FROM runtime AS benchmark-check
RUN --network=none --mount=type=bind,from=build,source=/benchmark-test,target=/tmp/benchmark-test \
    logos-orchestrator seed-answers --help && LOGOS_TEST_GUIDELLM=1 /tmp/benchmark-test -test.v -test.run='^TestInstalledGuideLLMMeasuresLocalDataset$'

FROM runtime AS e2e
ENV HF_HUB_OFFLINE=1

FROM runtime AS production
