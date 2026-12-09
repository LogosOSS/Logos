FROM python:3.13-slim-trixie@sha256:168d3a5d10f2152f8e8d77b6843ac82c22a846cfefeef7afdf9aa630404e82a7 AS download
COPY logos-orchestrator/go/embeddings/fetch_runtime.py /fetch.py

FROM download AS native-library
ARG TARGETARCH
RUN python /fetch.py "$TARGETARCH" /opt/encoder

FROM download AS graph
RUN python /fetch.py graph /opt/encoder

FROM golang:1.26.11-bookworm@sha256:ea47ee45f1284d60f9cc09cb2c3bb4f508c256b640bd8bb30342ff13d1adcb52 AS build
WORKDIR /src/logos-orchestrator/go
COPY logos-gateway/go.mod logos-gateway/go.sum /src/logos-gateway/
COPY logos-orchestrator/go/go.mod logos-orchestrator/go/go.sum ./
RUN go mod download
COPY logos-gateway/minilm /src/logos-gateway/minilm
COPY logos-gateway/credentials /src/logos-gateway/credentials
COPY logos-gateway/modelnames /src/logos-gateway/modelnames
COPY logos-gateway/billingcounts /src/logos-gateway/billingcounts
COPY logos-orchestrator/go ./
COPY --from=graph /opt/encoder/ /opt/encoder/
COPY --from=native-library /opt/encoder/ /opt/encoder/
ENV LOGOS_ENCODER_DIR=/opt/encoder
RUN --mount=type=cache,target=/root/.cache/go-build go test -mod=readonly ./... && go build -mod=readonly -trimpath -o /orchestrator .

FROM debian:12.15-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e
ENV LOGOS_ENCODER_DIR=/opt/encoder
COPY --from=build /opt/encoder/ /opt/encoder/
COPY logos-gateway/licenses/Apache-2.0.txt /opt/encoder/LICENSE-model
COPY --from=build /orchestrator /usr/local/bin/logos-orchestrator
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
USER 65534:65534
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/logos-orchestrator"]
