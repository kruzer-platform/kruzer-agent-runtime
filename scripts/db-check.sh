#!/usr/bin/env bash
# Runs the tests of the record of runs against a real Postgres, in a throwaway container, and
# fails if any of them was skipped: that would be a green check that tried nothing.
# The major version is the one of deploy/base/database.yaml.
set -euo pipefail
cd "$(dirname "$0")/.."
image=postgres:18.7@sha256:6ffe8a1f493d046f17c6ba72238347d9b9c63bf90d1dd385ecee394942eaf8bc
# Only this machine reaches it, and it lives a few seconds: no password.
id="$(docker run -d --rm -e POSTGRES_HOST_AUTH_METHOD=trust -p 127.0.0.1::5432 "$image")"
trap 'docker rm -f "$id" >/dev/null 2>&1 || true' EXIT
port="$(docker port "$id" 5432/tcp | sed 's/.*://')"
# On TCP: while it initializes, the image starts a first server that only has its socket.
ready=0
for _ in $(seq 60); do
  if docker exec "$id" pg_isready -q -h 127.0.0.1 -U postgres; then ready=1; break; fi
  sleep 0.5
done
[ "$ready" = 1 ] || { echo "db-check: Postgres did not start" >&2; exit 1; }
out="$(TEST_DATABASE_URL="postgres://postgres@127.0.0.1:$port/postgres?sslmode=disable" \
  go test -race -count=1 -timeout 60s -v ./internal/runs 2>&1)" || { echo "$out"; exit 1; }
if grep -E '^--- SKIP' <<<"$out"; then echo "db-check: tests were skipped" >&2; exit 1; fi
grep -E '^(--- |ok)' <<<"$out"
