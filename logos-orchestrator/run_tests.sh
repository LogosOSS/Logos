#!/usr/bin/env bash
# Run the controller tests, including integration cases when test DSNs are set.
set -euo pipefail
cd "$(dirname "$0")/go"
case "${1:-}" in
  unit|all) shift ;;
esac
go vet -mod=readonly ./...
exec go test -mod=readonly -race "$@" ./...
