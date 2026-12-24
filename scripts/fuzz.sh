#!/usr/bin/env bash
#
# scripts/fuzz.sh [<package pattern>...] — run every fuzz target of the
# workspace for FUZZTIME each (default 10s). `make fuzz` is the same.
#
#   bash scripts/fuzz.sh                          every module
#   FUZZTIME=5m bash scripts/fuzz.sh ./kit/ws     one package, longer
#
# `go test -fuzz` takes one target of one package at a time, so this script
# finds the targets (func FuzzX in the packages' tests) and runs them one after
# another. New targets need no registration. The seeds alone already run in
# every plain `go test`, so in `make check` too.
#
# A crash does not stop the run: every target gets its turn, and the script
# fails at the end. Go writes the failing input to
# <package>/testdata/fuzz/<target>/; commit it with the fix, and it is a
# regression test from then on.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
# shellcheck source=../tools/versions.env
. tools/versions.env
export GOTOOLCHAIN="${GOTOOLCHAIN:-go$GO_VERSION}"
FUZZTIME="${FUZZTIME:-10s}"

patterns=("$@")
if [ "${#patterns[@]}" -eq 0 ]; then
	while IFS= read -r m; do patterns+=("./$m/..."); done < <(bash scripts/modules.sh)
fi

# "<import path> <target>" per line. The list comes from `go test -list`, so
# build constraints are respected; only packages that mention a target at all
# are compiled for it.
dirs="$(go list -f '{{.Dir}}{{range .TestGoFiles}} {{.}}{{end}}{{range .XTestGoFiles}} {{.}}{{end}}' "${patterns[@]}")"
targets=()
while read -r dir files; do
	[ -n "$files" ] || continue
	# shellcheck disable=SC2086 # Go file names hold no spaces
	(cd "$dir" && grep -qE '^func Fuzz[A-Za-z0-9_]*\(' $files) || continue
	list="$(cd "$dir" && go test -list '^Fuzz' .)"
	while IFS= read -r t; do targets+=("$dir $t"); done < <(grep '^Fuzz' <<<"$list")
done <<<"$dirs"
if [ "${#targets[@]}" -eq 0 ]; then
	echo "FUZZ FAILED: no fuzz target in ${patterns[*]}"
	exit 1
fi

failed=()
for entry in "${targets[@]}"; do
	dir="${entry% *}" target="${entry##* }"
	name="${dir#"$ROOT"/} $target"
	echo "== $name ($FUZZTIME)"
	(cd "$dir" && go test -run '^$' -fuzz "^$target\$" -fuzztime "$FUZZTIME" .) || failed+=("$name")
done
if [ "${#failed[@]}" -gt 0 ]; then
	echo "FUZZ FAILED:"
	printf '  %s\n' "${failed[@]}"
	exit 1
fi
echo "FUZZ PASSED (${#targets[@]} targets, $FUZZTIME each)"
