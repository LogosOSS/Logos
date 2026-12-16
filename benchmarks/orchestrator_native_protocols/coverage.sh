#!/usr/bin/env bash
# Build separate binaries so instrumentation never affects the paired measurements.
set -euo pipefail
out="$RUNNER_TEMP/native-coverage"
mkdir -p "$out/controller" "$out/worker" "$out/profiles"
docker build --target build -f logos-orchestrator/Dockerfile -t controller-build:test .
docker run --rm --network none -v "$out:/out" controller-build:test \
  go build -mod=readonly -cover -covermode=atomic -trimpath -o /out/orchestrator .
docker run --rm --network none -v "$RUNNER_TEMP:/out" -e CGO_ENABLED=0 native-worker:test \
  go build -mod=readonly -cover -covermode=atomic -trimpath -o /out/worker .
docker build -t controller-coverage:test -f - "$out" <<'DOCKERFILE'
FROM native-controller:test
COPY orchestrator /usr/local/bin/logos-orchestrator
DOCKERFILE
# Match the non-root UID in the runtime image. The worker fixture runs as root.
sudo chown 10001:10001 "$out/controller"
mapfile -t args < "$RUNNER_TEMP/release-args"
args+=(--smoke --coverage-dir "$out" --native-orchestrator controller-coverage:test)
for scenario in native media structured decision node; do
  mode=()
  if [ "$scenario" != native ]; then mode+=("--$scenario"); fi
  python3 benchmarks/orchestrator_native_protocols/compare.py "${args[@]}" "${mode[@]}" \
    --output "$RUNNER_TEMP/results/$scenario"
done
for suite in orchestrator_nightly/measure orchestrator_manual_benchmarks/compare orchestrator_nightly/lifecycle; do
  python3 "benchmarks/$suite.py" "${args[@]}" --output "$RUNNER_TEMP/results/$suite"
done
for service in controller worker; do
  docker run --rm --network none -v "$out:/out" controller-build:test \
    go tool covdata textfmt -i="/out/$service" -o="/out/profiles/$service.out"
done
