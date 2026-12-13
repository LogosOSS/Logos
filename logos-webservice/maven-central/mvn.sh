#!/bin/sh
# Run Maven against Central. Central answers shared CI runner addresses with
# HTTP 429 for many minutes at a time, so waiting does not help. If the first
# run fails, run the same goals once more through Google's mirror of Central,
# which serves the same artifacts and checksums. A real build failure fails
# both runs.
set -u
mvn "$@" && exit 0
echo "Maven failed against Central; retrying through the mirror in settings.xml." >&2
exec mvn -U -s "$(dirname "$0")/settings.xml" "$@"
