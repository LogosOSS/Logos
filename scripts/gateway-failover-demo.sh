#!/usr/bin/env bash
# Demonstrates that killing one logos-gateway replica is not user-visible
# on the public inference gateway (/v1, /openai, /jobs) — see
# docs/deployment.md#failover-verification.
#
# Fires a steady stream of unauthenticated GET /v1/models requests at the
# gateway, kills one gateway container partway through, and fails unless
# every request returns the gateway's expected 401 (no API key). Connection
# errors (000), 5xx, and other statuses (including rate-gateway 429) count as
# failures — they do not prove a live gateway replica answered.
#
# Usage:
#   scripts/gateway-failover-demo.sh [BASE_URL] [DURATION_SECONDS]
#
# Prerequisites: the target compose stack already up with
# LOGOS_GATEWAY_REPLICAS>=2 (or `--scale logos-gateway=2`). Override
# COMPOSE_FILE to point at a non-dev stack (e.g. COMPOSE_FILE=docker-compose.yaml).

set -euo pipefail

BASE_URL="${1:-http://localhost:18081}"
DURATION="${2:-30}"
COMPOSE_FILE="${COMPOSE_FILE:-docker-compose.dev.yaml}"
KILL_AFTER="${KILL_AFTER:-5}"

cd "$(dirname "$0")/.."

ready=0
KILL_TARGET=""
while IFS= read -r cid; do
  if [ -n "$cid" ] && [ "$(docker inspect --format '{{.State.Health.Status}}' "$cid")" = healthy ]; then
    ready=$((ready + 1))
    KILL_TARGET="$cid"
  fi
done < <(docker compose -f "$COMPOSE_FILE" ps --status running -q logos-gateway)
if [ "$ready" -lt 2 ]; then
  echo "Need two healthy logos-gateway replicas under $COMPOSE_FILE (found $ready)." >&2
  echo "Start with: docker compose -f $COMPOSE_FILE up -d --scale logos-gateway=2" >&2
  exit 1
fi

RESULTS_FILE="$(mktemp)"
PROBE_EXIT=0
trap '
  rm -f "$RESULTS_FILE"
  # Restore the killed replica so a successful (or failed) run does not leave
  # the stack at reduced redundancy.
  docker start "$KILL_TARGET" >/dev/null 2>&1 || true
' EXIT

probe() {
  local result
  if ! result=$(curl -s -o /dev/null -w '%{http_code} %{time_total}' --max-time 5 "$BASE_URL/v1/models"); then
    result="000 0"
  fi
  echo "$result" >>"$RESULTS_FILE"
}

echo "Firing requests at $BASE_URL/v1/models for ${DURATION}s; killing $KILL_TARGET after ${KILL_AFTER}s..."

(
  END=$((SECONDS + DURATION))
  while [ "$SECONDS" -lt "$END" ]; do
    probe
    sleep 0.2
  done
) &
LOAD_PID=$!

sleep "$KILL_AFTER"
echo "Killing $KILL_TARGET ..."
docker kill "$KILL_TARGET" >/dev/null

# Always record at least one post-kill probe so short DURATION/KILL_AFTER
# combinations cannot PASS without testing failover.
probe

wait "$LOAD_PID"

TOTAL=$(wc -l <"$RESULTS_FILE")
# Unauthenticated /v1/models must return 401 from a live gateway. Treating
# every 4xx as success would accept rate-gateway 429 under throttling.
FAILED=$(awk '$1 != "401" {c++} END{print c+0}' "$RESULTS_FILE")
MAX_LATENCY=$(awk '{if ($2 > m) m = $2} END{printf "%.0f\n", m * 1000}' "$RESULTS_FILE")

echo "Requests: $TOTAL, failed (not 401): $FAILED, max latency: ${MAX_LATENCY}ms"
if [ "$FAILED" -gt 0 ]; then
  echo "FAIL: killing one replica was user-visible ($FAILED failed requests)." >&2
  PROBE_EXIT=1
  exit 1
fi
echo "PASS: no failed requests while one replica was killed."
exit "$PROBE_EXIT"
