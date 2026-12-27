#!/usr/bin/env bash
# Shared fixture for isolated instrumented tests and uninstrumented comparisons.
set -euo pipefail
git fetch --depth=1 --no-tags ./reference HEAD
test "$(git rev-parse FETCH_HEAD)" = "$BASE"
image="ghcr.io/logososs/logos-orchestrator:$BASE"
# Only retry a timed-out registry request. A missing image or revision
# mismatch must fail before any measurements are recorded.
for attempt in 1 2 3; do
  if output=$(docker pull "$image" 2>&1); then
    printf '%s\n' "$output"
    break
  fi
  printf '%s\n' "$output" >&2
  case "$output" in
    *"context deadline exceeded"*|*"Client.Timeout exceeded"*|*"TLS handshake timeout"*|*"i/o timeout"*) ;;
    *) exit 1 ;;
  esac
  if (( attempt == 3 )); then
    exit 1
  fi
  sleep "$((5 * attempt))"
done
test "$(docker inspect -f '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$image")" = "$BASE"
docker tag "$image" reference-controller:test
docker build --target benchmark-check -t benchmark-check:test -f logos-orchestrator/Dockerfile .
docker build --target production -t native-controller:test -f logos-orchestrator/Dockerfile .
docker build --target native -t native-only:test -f logos-orchestrator/Dockerfile .
mkdir -p "$RUNNER_TEMP/results"
docker image inspect reference-controller:test native-only:test native-controller:test \
  --format '{"id":"{{.Id}}","tag":"{{index .RepoTags 0}}","bytes":{{.Size}}}' > "$RUNNER_TEMP/results/images.jsonl"
docker build -f reference/e2e/harness/nodesim/Dockerfile -t worker-fixture:test reference
docker build --target control-build -f logos-workernode/Dockerfile -t native-worker:test logos-workernode
id=$(docker create native-worker:test)
docker cp "$id:/worker" "$RUNNER_TEMP/worker"
docker rm "$id"
docker build --output "type=local,dest=$RUNNER_TEMP/aisim" benchmarks/aisim
compose=(docker compose -p release -f e2e/harness/stack/docker-compose.e2e.yaml)
"${compose[@]}" up --build -d --wait logos-db
"${compose[@]}" run --build --no-deps --rm migrate
"${compose[@]}" run --no-deps --rm seed
db=$("${compose[@]}" ps -q logos-db)
docker network create --internal release-replay
docker network connect --alias logos-db release-replay "$db"
docker exec "$db" createdb -U postgres --template logosdb logos_migration_inference
# Keep the replay client and its database driver independent of the measured servers.
# This is the Python fixture used for native stack coverage, pinned to its published digest.
client=ghcr.io/logososs/logos-orchestrator@sha256:23f33cd45b7196b1422fc65825415faaa3f0ed5993d2b64d9710eb0ad59253de
docker run --rm --network release-replay \
  -e LOGOS_DB_URL=postgresql://postgres:root@logos-db:5432/logos_migration_inference \
  -e PYTHONPATH=/fixture -v "$PWD/e2e:/fixture:ro" \
  -v "$PWD/benchmarks/gpu_worker/warm_inference/seed.py:/seed.py:ro" \
  --entrypoint python "$client" /seed.py
printf '%s\n' --base "$BASE" --network release-replay --db-container "$db" --worker-image worker-fixture:test \
  --orchestrator-image reference-controller:test --client-image "$client" --candidate "$RUNNER_TEMP/worker" \
  --aisim "$RUNNER_TEMP/aisim/logos-aisim-lane" --controller-cpus 0,1 --worker-cpus 2 --client-cpus 3 \
  --native-orchestrator native-controller:test > "$RUNNER_TEMP/release-args"
