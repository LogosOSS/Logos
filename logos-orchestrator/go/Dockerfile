FROM golang:1.26.11-alpine@sha256:ecb67f987aa1a57794c91d19ade7ae0209f2f0f5496aaef9e6ae85ddf92d02ab AS build
WORKDIR /src/logos-orchestrator/go
COPY logos-gateway/go.mod logos-gateway/go.sum /src/logos-gateway/
COPY logos-orchestrator/go/go.mod logos-orchestrator/go/go.sum ./
RUN go mod download
COPY logos-gateway/minilm /src/logos-gateway/minilm
COPY logos-gateway/credentials /src/logos-gateway/credentials
COPY logos-gateway/modelnames /src/logos-gateway/modelnames
COPY logos-gateway/billingcounts /src/logos-gateway/billingcounts
COPY logos-orchestrator/go ./
RUN go test -mod=readonly ./... && CGO_ENABLED=0 go build -mod=readonly -trimpath -o /orchestrator .

FROM scratch
COPY --from=build /orchestrator /usr/local/bin/logos-orchestrator
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
USER 65534:65534
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/logos-orchestrator"]
