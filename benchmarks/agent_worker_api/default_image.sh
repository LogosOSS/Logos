#!/bin/sh
# A plain docker run starts the Core. Check the commands in both generations of worker Compose.
set -eu
image=${1:?pass the aggregate agent image}
cid=
heartbeat=$(mktemp)
cleanup() {
  rm -f "$heartbeat"
  if [ -n "$cid" ]; then docker rm -f "$cid" >/dev/null; fi
}
trap cleanup EXIT
start() {
  cid=$(docker run -d --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
    --add-host sandbox-model-listener:127.0.0.1 --memory 256m \
    -e LOGOS_AGENT_EGRESS_GRANT_SOCKET=/run/logos-egress/grants.sock -e DB_HOST=127.0.0.1 -e LOGOS_AGENT_CORE_URL=https://127.0.0.1 \
    -e LOGOS_AGENT_TRIGGERS_ENABLED=false -e LOGOS_AGENT_SECURITY_ENABLED=false "$image" "$@")
}
probe() {
  attempt=0
  until docker exec "$cid" "$@" >/dev/null 2>&1; do
    attempt=$((attempt + 1))
    if [ "$attempt" -ge 30 ] || [ "$(docker inspect --format '{{.State.Running}}' "$cid")" != true ]; then
      docker logs "$cid"; exit 1
    fi
    sleep 1
  done
}
finish() {
  docker rm -f "$cid" >/dev/null
  cid=
}

start
test "$(docker inspect --format '{{.Path}}' "$cid")" = /usr/local/bin/logos-agent-api
probe /usr/local/bin/logos-agent-api --healthcheck
docker exec "$cid" /usr/local/bin/logos-agent-health core
docker stop -t 8 "$cid" >/dev/null
test "$(docker inspect --format '{{.State.ExitCode}}' "$cid")" = 0
finish

docker run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
  -v "$heartbeat:/run/logos-agent-worker/heartbeat:ro" --memory 256m "$image" python -m app.worker --healthcheck
for mode in local cloud; do
  start python -m app.worker_model "$mode"
  probe /usr/local/bin/logos-model-relay healthcheck
  docker exec "$cid" python -c "import urllib.request; urllib.request.urlopen('http://sandbox-model-listener/healthz', timeout=3).close()"
  docker top "$cid" -eo pid,args | grep -Eq "^[[:space:]]*[0-9]+[[:space:]]+/usr/local/bin/logos-model-relay $mode$"
  finish
done
start python -m app.egress_proxy --worker
probe /usr/local/bin/logos-model-relay egress-healthcheck
finish
start /usr/local/bin/logos-model-relay egress
probe python -c "import socket; socket.create_connection(('127.0.0.1', 3128), 3).close()"
finish
