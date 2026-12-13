#!/usr/bin/env bash
# Install the polling deployer on a dedicated Linux worker after provisioning its .env and relay key.
set -euo pipefail

tag=${1:-}
if [[ $# -lt 1 || $# -gt 2 || ! "$tag" =~ ^((pr-[0-9]+-)?[a-f0-9]{40}|[0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z0-9.-]+)?)$ ]]; then
    echo "Usage: $0 <full commit tag, pr-number-fullsha, or release version> [project directory]" >&2
    exit 2
fi
project=$(cd "${2:-/opt/logos-agent-worker}" && pwd -P)
if [[ ! -r "$project/.env" ]]; then
    echo "Provision $project/.env and the worker relay key before installing the deployer." >&2
    exit 1
fi

export NODE_MANAGER_PROJECT_DIR="$project" IMAGE_TAG="$tag"
if [[ -f "$project/.docker/config.json" ]]; then
    export DOCKER_CONFIG="$project/.docker"
fi
compose=(docker compose --project-directory "$project" --env-file "$project/.env")
image=$("${compose[@]}" -f - config --images <<'YAML'
services:
  deployer:
    image: ${REGISTRY:-ghcr.io/logososs}/logos-node-manager:${IMAGE_TAG:?}
YAML
)
docker pull "$image"
temporary=$(mktemp -d "$project/.agent-worker-install.XXXXXX")
carrier=
cleanup() {
    if [[ -n "$carrier" ]]; then docker rm -v "$carrier" >/dev/null; fi
    rm -rf -- "$temporary"
}
trap cleanup EXIT
carrier=$(docker create "$image")
docker cp "$carrier:/compose/agent-worker-deployer.yml" "$temporary/deployer.yml"
docker cp "$carrier:/compose/agent-worker.yaml" "$temporary/worker.yaml"
"${compose[@]}" -f "$temporary/deployer.yml" config -q
# Check the host settings against the bundle. The actual digests are resolved for the build ordered by Logos.
printf -v placeholder '%064d' 0
LOGOS_AGENT_IMAGE_SHA256=$placeholder LOGOS_AGENT_WORKSPACE_IMAGE_SHA256=$placeholder \
    "${compose[@]}" -f "$temporary/worker.yaml" config -q
mkdir -p "$project/node-manager"
mv -f "$temporary/deployer.yml" "$project/docker-compose.deployer.yml"
"${compose[@]}" -p logos-agent-worker-deployer -f "$project/docker-compose.deployer.yml" up -d --wait
