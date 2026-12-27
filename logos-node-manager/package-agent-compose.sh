#!/bin/sh
# A publisher that builds only the runner image also ships its API and relays.
# Choose the image layout at build time, before a deployment can start.
set -eu
cd "$2"
case "$1" in
    split) exit 0 ;;
    combined) ;;
    *) echo "Unknown Agent image layout" >&2; exit 1 ;;
esac

# Fail the build if the Compose layout no longer matches these substitutions.
test "$(grep -cF '/logos-agent-core:' core.yaml)" = 1
test "$(grep -cF 'image: ${LOGOS_AGENT_MODEL_RELAY_IMAGE:' agent-worker.yaml)" = 1
sed 's|/logos-agent-core:|/logos-agent:|' core.yaml > core.tmp
# Both gateways inherit the digest-pinned image from the worker-service anchor.
sed '/image: ${LOGOS_AGENT_MODEL_RELAY_IMAGE:/d' agent-worker.yaml > worker.tmp
mv core.tmp core.yaml
mv worker.tmp agent-worker.yaml
