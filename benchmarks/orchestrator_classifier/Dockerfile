FROM python:3.13-slim-trixie@sha256:168d3a5d10f2152f8e8d77b6843ac82c22a846cfefeef7afdf9aa630404e82a7 AS download
COPY benchmarks/orchestrator_classifier/fetch_runtime.py /fetch.py

FROM download AS native-library
ARG TARGETARCH
RUN python /fetch.py "$TARGETARCH" /opt/encoder

FROM download AS fetch-graph
RUN python /fetch.py graph /opt/graph

FROM scratch AS graph
COPY --from=fetch-graph /opt/graph/ /
COPY logos-gateway/licenses/Apache-2.0.txt /LICENSE-model

FROM golang:1.26.11-bookworm@sha256:ea47ee45f1284d60f9cc09cb2c3bb4f508c256b640bd8bb30342ff13d1adcb52 AS build
WORKDIR /src/logos-orchestrator/go
COPY logos-gateway/go.mod logos-gateway/go.sum /src/logos-gateway/
COPY logos-orchestrator/go/go.mod logos-orchestrator/go/go.sum ./
RUN go mod download
COPY logos-gateway/minilm /src/logos-gateway/minilm
COPY logos-orchestrator/go/embeddings ./embeddings
COPY benchmarks/orchestrator_classifier/encoder.go ./cmd/replay/
COPY --from=graph / /opt/encoder/
COPY --from=native-library /opt/encoder/ /opt/encoder/
RUN echo "1de3905029190b398c7d300b530e320cf4b5e7d3dfb9af1429ebd73fd9a16faf  /opt/encoder/encoder.onnx" | sha256sum -c - && echo "07eced375cec144d27c900241f3e339478dec958f92fddbc551f295c992038a3  /opt/encoder/vocab.txt" | sha256sum -c -
ENV LOGOS_ENCODER_DIR=/opt/encoder
RUN go test -mod=readonly ./embeddings && go build -mod=readonly -trimpath -o /replay ./cmd/replay
USER 65534:65534
ENTRYPOINT ["/replay"]
