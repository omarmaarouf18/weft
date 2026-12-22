#!/usr/bin/env bash
# scripts/compose-validate.sh — validate deploy/docker-compose.yml, alone and
# with the mTLS overlay deploy/docker-compose.mtls.yml, with placeholder
# values (never real secrets).
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT/deploy"
env_file="$(mktemp)"
trap 'rm -f "$env_file"' EXIT
grep -oE '\$\{[A-Z0-9_]+' docker-compose.yml | sed 's/\${//' | sort -u | sed 's/$/=CHANGE_ME_placeholder/' >"$env_file"
docker compose -f docker-compose.yml --env-file "$env_file" config --quiet
docker compose -f docker-compose.yml -f docker-compose.mtls.yml --env-file "$env_file" config --quiet
echo "compose: OK"
