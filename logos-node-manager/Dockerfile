# The Docker command line and the Compose plugin come from the official CLI image. The tag is pinned like the other
# build tools in this repo, so an engine release cannot change what lands in the image without a bump here. The command
# line talks to the engine of the host through the mounted socket and is compatible with older engines.
FROM docker:29.10.2-cli AS docker-cli

FROM golang:1.26.11-alpine@sha256:ecb67f987aa1a57794c91d19ade7ae0209f2f0f5496aaef9e6ae85ddf92d02ab AS build
WORKDIR /src
COPY logos-node-manager/go/go.mod logos-node-manager/go/*.go ./
ARG SMOKE_COVERAGE=false
RUN if [ "$SMOKE_COVERAGE" = true ]; then set -- -cover -covermode=atomic; else set --; fi \
    && CGO_ENABLED=0 go build -mod=readonly -trimpath "$@" -o /node-manager .

FROM alpine:3.24.0@sha256:a2d49ea686c2adfe3c992e47dc3b5e7fa6e6b5055609400dc2acaeb241c829f4
COPY --from=docker-cli /usr/local/bin/docker /usr/local/bin/docker
COPY --from=docker-cli /usr/local/libexec/docker/cli-plugins/docker-compose /usr/local/libexec/docker/cli-plugins/docker-compose
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /node-manager /usr/local/bin/node-manager

# The compose files of this commit, for the hosts to take out of the image of a tag: the manager of a host reads
# /compose/core.yaml or /compose/worker.yml from it (see go/bundle.go), so that the settings of a deployment always
# match its images. The self-update of the manager reads the file of the manager's own service: on a core host that is
# /compose/deployer.yml, on a worker host the service is part of worker.yml. The label says that the image has the
# files. Its value is the version of this layout. A file that is added to the layout does not change the version, because
# a manager that does not know the file does not read it.
COPY docker-compose.yaml /compose/core.yaml
COPY logos-workernode/docker-compose.yml /compose/worker.yml
COPY logos-node-manager/docker-compose.core.yml /compose/deployer.yml
COPY logos-agent/compose.worker.yaml /compose/agent-worker.yaml
COPY logos-node-manager/docker-compose.agent-worker.yml /compose/agent-worker-deployer.yml
# Publishers without separate Agent packages ship all three programs in the runner.
ARG AGENT_IMAGE_LAYOUT=combined
RUN --mount=type=bind,source=logos-node-manager/package-agent-compose.sh,target=/tmp/agent-compose.sh \
    sh /tmp/agent-compose.sh "$AGENT_IMAGE_LAYOUT" /compose
LABEL io.logos.compose-bundle="1"

# Marks every image of the manager. The clean-up of unused ones uses this label: once a newer image is pulled, an older
# one has no name left, so the label is the only thing that still identifies it.
LABEL io.logos.component="node-manager"

# Runs as root on purpose: the Docker socket of the host belongs to root, and the manager's only job is to use it.
ENTRYPOINT ["node-manager"]
CMD ["run"]
