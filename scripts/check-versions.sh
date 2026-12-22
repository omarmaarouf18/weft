#!/usr/bin/env bash
#
# scripts/check-versions.sh — Go version drift guard.
#
# GO_VERSION in tools/versions.env is canonical for the active toolchain:
#   go.work and each module's go.mod: `toolchain go<GO_VERSION>`
#   kit and drivers/* `go` directive: stays at the library floor (all library
#   modules must match kit/go.mod and stay <= GO_VERSION)
#   go.work and non-library modules `go` directive: between the library floor and GO_VERSION
#   .github/workflows/*.yml: every hardcoded `go-version:` line
#   Dockerfile: `FROM golang:<GO_VERSION>`
#   docs/COMPATIBILITY.md "Supported platforms": the Go floor it promises is
#   the kit/go.mod `go` directive (scripts/go-floor.sh tests that floor in CI)
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
# shellcheck source=../tools/versions.env
. tools/versions.env
want_lang="${GO_VERSION%.*}.0"
want_tc="go$GO_VERSION"
fail=0

# semver_le A B returns 0 if version A <= version B (dot-separated numeric tuples).
semver_le() {
	awk -v a="$1" -v b="$2" 'BEGIN {
		na = split(a, pa, ".")
		nb = split(b, pb, ".")
		n = (na > nb ? na : nb)
		for (i = 1; i <= n; i++) {
			va = (i <= na ? pa[i] + 0 : 0)
			vb = (i <= nb ? pb[i] + 0 : 0)
			if (va < vb) exit 0
			if (va > vb) exit 1
		}
		exit 0
	}'
}

kit_lang=$(awk '/^go [0-9]/ {print $2; exit}' kit/go.mod)
if [ -z "$kit_lang" ]; then
	echo "BLOCKED: kit/go.mod has no go directive"
	fail=1
elif ! semver_le "$kit_lang" "$want_lang"; then
	echo "BLOCKED: kit/go.mod declares go '$kit_lang', above $want_lang"
	fail=1
fi

for f in go.work $(bash scripts/modules.sh | sed 's#$#/go.mod#'); do
	lang=$(awk '/^go [0-9]/ {print $2; exit}' "$f")
	tc=$(awk '/^toolchain / {print $2; exit}' "$f")
	if [ -z "$lang" ]; then
		echo "BLOCKED: $f has no go directive"
		fail=1
	else
		case "$f" in
		kit/go.mod|drivers/*/go.mod)
			if [ -n "$kit_lang" ] && [ "$lang" != "$kit_lang" ]; then
				echo "BLOCKED: library module $f declares go '$lang', want floor $kit_lang"
				fail=1
			fi
			;;
		*)
			if [ -n "$kit_lang" ] && ! semver_le "$kit_lang" "$lang"; then
				echo "BLOCKED: $f declares go '$lang', below library floor $kit_lang"
				fail=1
			elif ! semver_le "$lang" "$want_lang"; then
				echo "BLOCKED: $f declares go '$lang', above $want_lang"
				fail=1
			fi
			;;
		esac
	fi
	[ "$tc" = "$want_tc" ] || { echo "BLOCKED: $f declares toolchain '${tc:-NONE}', want $want_tc"; fail=1; }
done

found=0
for wf in .github/workflows/*.yml; do
	[ -f "$wf" ] || continue
	for v in $(grep -oE "go-version:[[:space:]]*['\"]?[0-9][0-9.]*" "$wf" | grep -oE "[0-9][0-9.]*$" || true); do
		found=1
		[ "$v" = "$GO_VERSION" ] || { echo "BLOCKED: $wf uses go-version $v, want $GO_VERSION"; fail=1; }
	done
done
[ "$found" -eq 1 ] || { echo "BLOCKED: no go-version line in .github/workflows"; fail=1; }

for v in $(grep -oE "FROM golang:[0-9][0-9.]*" Dockerfile | grep -oE "[0-9][0-9.]*$"); do
	[ "$v" = "$GO_VERSION" ] || { echo "BLOCKED: Dockerfile uses golang:$v, want $GO_VERSION"; fail=1; }
done

doc_floor=$(sed -n 's/^| Go (library modules) | \*\*\([0-9][0-9.]*\)\*\*.*/\1/p' docs/COMPATIBILITY.md | head -1)
if [ -z "$doc_floor" ]; then
	echo "BLOCKED: docs/COMPATIBILITY.md has no 'Go (library modules)' row in Supported platforms"
	fail=1
elif [ -n "$kit_lang" ] && [ "$doc_floor" != "$kit_lang" ]; then
	echo "BLOCKED: docs/COMPATIBILITY.md promises Go $doc_floor, but kit/go.mod declares go $kit_lang"
	fail=1
fi

[ "$fail" -eq 0 ] && echo "versions: OK (Go $GO_VERSION, floor ${kit_lang:-?})"
exit "$fail"
