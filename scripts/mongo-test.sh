#!/usr/bin/env bash
# scripts/mongo-test.sh — run the tests of every module that has MongoDB tests
# against the server in TEST_MONGO_URI (`make mongo-test`). CI runs it once per
# supported MongoDB version (docs/COMPATIBILITY.md, "Supported platforms").
#
# Modules are found by their use of TEST_MONGO_URI, so a new store test joins
# the matrix without a change here. The server must be a throwaway one: the
# tests create and drop databases on it.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
# shellcheck source=../tools/versions.env
. tools/versions.env
export GOTOOLCHAIN="${GOTOOLCHAIN:-go$GO_VERSION}"

[ -n "${TEST_MONGO_URI:-}" ] || { echo "set TEST_MONGO_URI to a throwaway MongoDB (without it the MongoDB tests skip)"; exit 1; }

pkgs=()
mapfile -t modules < <(bash scripts/modules.sh)
for m in "${modules[@]}"; do
	if grep -rqw --include='*.go' TEST_MONGO_URI "$m"; then pkgs+=("./$m/..."); fi
done
[ "${#pkgs[@]}" -gt 0 ] || { echo "no module uses TEST_MONGO_URI"; exit 1; }

printf 'MongoDB tests: %s\n' "${pkgs[*]}"
go test -race -count=1 "${pkgs[@]}"
