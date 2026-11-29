#!/usr/bin/env bash
# Starts a throwaway Postgres on a random host port, runs the given command
# with DATABASE_URL pointing at it, and removes the container afterwards.
set -euo pipefail

name="basket-pg-$$"
cleanup() { docker rm -f "$name" >/dev/null 2>&1 || true; }
trap cleanup EXIT

docker run -d --name "$name" -e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=basket_test \
  -p 127.0.0.1::5432 postgres:16 >/dev/null
port=$(docker port "$name" 5432/tcp | head -1 | sed 's/.*://')

for _ in $(seq 1 60); do
  if docker exec "$name" pg_isready -U postgres -d basket_test >/dev/null 2>&1; then ready=1; break; fi
  sleep 1
done
[ "${ready:-}" = 1 ] || { echo "postgres did not become ready" >&2; exit 1; }
# pg_isready answers during init before the final restart; wait for a real query.
for _ in $(seq 1 30); do
  docker exec "$name" psql -U postgres -d basket_test -tAc 'select 1' >/dev/null 2>&1 && break
  sleep 1
done

export DATABASE_URL="postgres://postgres:postgres@127.0.0.1:${port}/basket_test?sslmode=disable"
"$@"
