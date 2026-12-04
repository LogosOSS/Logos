FROM python:3.13-slim-trixie@sha256:168d3a5d10f2152f8e8d77b6843ac82c22a846cfefeef7afdf9aa630404e82a7 AS native-library
ARG TARGETARCH
COPY benchmarks/orchestrator_classifier/fetch_runtime.py /fetch.py
RUN python /fetch.py "$TARGETARCH" /opt/encoder

FROM scratch AS graph
ADD --chmod=0444 --checksum=sha256:1de3905029190b398c7d300b530e320cf4b5e7d3dfb9af1429ebd73fd9a16faf https://huggingface.co/sentence-transformers/all-MiniLM-L6-v2/resolve/1110a243fdf4706b3f48f1d95db1a4f5529b4d41/onnx/model_O2.onnx?download=true /encoder.onnx
ADD --chmod=0444 --checksum=sha256:07eced375cec144d27c900241f3e339478dec958f92fddbc551f295c992038a3 https://huggingface.co/sentence-transformers/all-MiniLM-L6-v2/resolve/1110a243fdf4706b3f48f1d95db1a4f5529b4d41/vocab.txt /vocab.txt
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
