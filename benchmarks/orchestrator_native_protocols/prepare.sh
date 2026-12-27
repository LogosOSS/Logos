#!/usr/bin/env bash
# Shared fixture for isolated instrumented tests and uninstrumented comparisons.
set -euo pipefail
git fetch --depth=1 --no-tags ./reference HEAD
test "$(git rev-parse FETCH_HEAD)" = "$BASE"
pull_controller() {
  local revision=$1 tag=$2 image output attempt
  image="ghcr.io/logososs/logos-orchestrator:$revision"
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
  test "$(docker inspect -f '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$image")" = "$revision"
  docker tag "$image" "$tag"
}

pull_controller "$BASE" reference-controller:test
# Keep the seed and HTTP clients on the same Python fixture as the
# instrumented smoke run. The two measured controllers use their own images.
client_revision=bf738a86f203ac95135f2bd7ec647aa0eb886d4e
if [[ "$BASE" == "$client_revision" ]]; then
  docker tag reference-controller:test replay-client:test
else
  pull_controller "$client_revision" replay-client:test
fi
docker build --target benchmark-check -t benchmark-check:test -f logos-orchestrator/Dockerfile .
docker build --target production -t native-controller:test -f logos-orchestrator/Dockerfile .
docker build --target native -t native-only:test -f logos-orchestrator/Dockerfile .
mkdir -p "$RUNNER_TEMP/results"
docker image inspect reference-controller:test native-only:test native-controller:test replay-client:test \
  --format '{"id":"{{.Id}}","tag":"{{index .RepoTags 0}}","bytes":{{.Size}}}' > "$RUNNER_TEMP/results/images.jsonl"
docker build -f reference/e2e/harness/nodesim/Dockerfile -t worker-fixture:test reference
build_worker() {
  local directory=$1 tag=$2 output=$3 id
  docker build --target control-build -f "$directory/Dockerfile" -t "$tag" "$directory"
  id=$(docker create "$tag")
  docker cp "$id:/worker" "$output"
  docker rm "$id"
}
build_worker logos-workernode native-worker:test "$RUNNER_TEMP/worker"
reference_args=(--orchestrator-image reference-controller:test --client-image replay-client:test)
if [[ -f reference/logos-orchestrator/go/go.mod ]]; then
  build_worker reference/logos-workernode reference-worker:test "$RUNNER_TEMP/reference-worker"
  reference_args+=(--reference-worker "$RUNNER_TEMP/reference-worker")
fi
docker build --output "type=local,dest=$RUNNER_TEMP/aisim" benchmarks/aisim
compose=(docker compose -p release -f e2e/harness/stack/docker-compose.e2e.yaml)
"${compose[@]}" up --build -d --wait logos-db
"${compose[@]}" run --build --no-deps --rm migrate
"${compose[@]}" run --no-deps --rm seed
db=$("${compose[@]}" ps -q logos-db)
docker network create --internal release-replay
docker network connect --alias logos-db release-replay "$db"
docker exec "$db" createdb -U postgres --template logosdb logos_migration_inference
docker run --rm --network release-replay \
  -e LOGOS_DB_URL=postgresql://postgres:root@logos-db:5432/logos_migration_inference \
  -e PYTHONPATH=/app/src:/fixture -v "$PWD/e2e:/fixture:ro" \
  -v "$PWD/benchmarks/gpu_worker/warm_inference/seed.py:/seed.py:ro" \
  --entrypoint python replay-client:test /seed.py
printf '%s\n' --base "$BASE" --network release-replay --db-container "$db" --worker-image worker-fixture:test \
  "${reference_args[@]}" --candidate "$RUNNER_TEMP/worker" \
  --aisim "$RUNNER_TEMP/aisim/logos-aisim-lane" --controller-cpus 0,1 --worker-cpus 2 --client-cpus 3 \
  --native-orchestrator native-controller:test > "$RUNNER_TEMP/release-args"
