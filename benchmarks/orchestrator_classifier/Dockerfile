FROM golang:1.26.11-bookworm@sha256:ea47ee45f1284d60f9cc09cb2c3bb4f508c256b640bd8bb30342ff13d1adcb52 AS build
RUN apt-get update && apt-get install -y --no-install-recommends libopenblas-pthread-dev=0.3.21+ds-4 && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY logos-gateway/go.mod logos-gateway/go.sum ./
COPY logos-gateway/minilm ./minilm
COPY benchmarks/orchestrator_classifier/encoder.go ./cmd/replay/
RUN go test -mod=readonly -tags=openblas ./minilm && CGO_ENABLED=1 go build -mod=readonly -tags=openblas -trimpath -o /replay ./cmd/replay
FROM build
ENTRYPOINT ["/replay"]
