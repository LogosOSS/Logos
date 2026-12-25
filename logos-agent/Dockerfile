# Older dedicated worker deployers also start the Go model relays from the pinned runner image.
FROM golang:1.26.11-alpine@sha256:ecb67f987aa1a57794c91d19ade7ae0209f2f0f5496aaef9e6ae85ddf92d02ab AS model-relay
WORKDIR /src
COPY logos-agent/model-relay/go.mod logos-agent/model-relay/*.go ./
RUN CGO_ENABLED=0 go build -mod=readonly -trimpath -o /model-relay .
COPY logos-agent/model-relay/cmd/agent-health ./cmd/agent-health
RUN CGO_ENABLED=0 go build -mod=readonly -trimpath -o /agent-health ./cmd/agent-health
COPY logos-agent/model-relay/cmd/worker-compat ./cmd/worker-compat
RUN CGO_ENABLED=0 go build -mod=readonly -trimpath -o /worker-compat ./cmd/worker-compat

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
COPY logos-agent/worker/go.mod logos-agent/worker/go.sum ./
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

# The aggregate image also accepts the exact commands in already-installed worker manifests.
FROM scratch
COPY --from=worker-build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=core-build /agent-api /usr/local/bin/logos-agent-api
COPY --from=worker-build /worker /usr/local/bin/logos-agent-worker
COPY --from=model-relay /model-relay /usr/local/bin/logos-model-relay
COPY --from=model-relay /agent-health /usr/local/bin/logos-agent-health
COPY --from=model-relay /worker-compat /usr/local/bin/python
ENV PATH=/usr/local/bin
EXPOSE 8082
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 CMD ["/usr/local/bin/logos-agent-health","core"]
CMD ["/usr/local/bin/logos-agent-api"]
