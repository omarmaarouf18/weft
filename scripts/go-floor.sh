#!/usr/bin/env bash
#
# scripts/go-floor.sh [--no-cross] — prove the Go version floor of the library
# modules (issue #27, docs/COMPATIBILITY.md "Supported platforms").
#
# The floor is the `go` directive of kit/go.mod; every driver has the same one
# (scripts/check-versions.sh). It is the oldest Go a consumer may build weft
# with, so this script builds, vets and tests kit and every driver with
# exactly that toolchain (GOTOOLCHAIN=go<floor>, fetched like any toolchain),
# not with the pinned one the rest of CI uses. It also says which dependency
# holds the floor where it is: a dependency's own `go` line is a floor weft
# cannot go below.
#
# Then cross builds (and vets) the library modules with the pinned toolchain
# for the platforms in the support matrix, with CGO_ENABLED=0. Tests run on
# the CI machine only (linux/amd64); the other platforms are build-checked.
#
#   make go-floor            # floor tests and cross builds
#   bash scripts/go-floor.sh --no-cross
#
# Needs the network the first time, to download the floor toolchain.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

cross=1
case "${1:-}" in
"") ;;
--no-cross) cross=0 ;;
*) echo "usage: scripts/go-floor.sh [--no-cross]" >&2; exit 2 ;;
esac

# The platforms of the support matrix (docs/COMPATIBILITY.md). Keep the two
# lists in step: check-versions.sh does not read this one.
PLATFORMS=(linux/amd64 linux/arm64 linux/386 linux/arm darwin/amd64 darwin/arm64 windows/amd64 windows/arm64 freebsd/amd64)

floor="$(awk '/^go [0-9]/ {print $2; exit}' kit/go.mod)"
[ -n "$floor" ] || { echo "GO FLOOR FAILED: kit/go.mod has no go directive"; exit 1; }
mapfile -t LIBS < <(bash scripts/modules.sh --libs)
pkgs=()
for lib in "${LIBS[@]}"; do pkgs+=("./$lib/..."); done
fail=0

echo "== floor: go $floor (kit/go.mod) for ${LIBS[*]}"
# What holds the floor: the highest go line among the libraries' dependencies.
for lib in "${LIBS[@]}"; do
	(cd "$lib" && GOWORK=off go list -m -f '{{if not .Main}}{{.GoVersion}} {{.Path}}{{end}}' all 2>/dev/null) || true
done | awk 'NF == 2' | sort -V -u | tail -1 | {
	read -r dv dp || true
	if [ -n "${dv:-}" ]; then echo "   highest go line among the dependencies: $dv ($dp)"; fi
}

log="$(mktemp)"
trap 'rm -f "$log"' EXIT
v="$(GOTOOLCHAIN="go$floor" go version | awk '{print $3}')"
[ "$v" = "go$floor" ] || { echo "GO FLOOR FAILED: asked for go$floor, got $v"; exit 1; }
echo "   toolchain: $v"
for step in build vet test; do
	args=()
	[ "$step" != test ] || args=(-race -count=1)
	if GOTOOLCHAIN="go$floor" go "$step" ${args[@]+"${args[@]}"} "${pkgs[@]}" >"$log" 2>&1; then
		echo "   ok: go $step on go$floor"
	else
		echo "   FAIL: go $step on go$floor"
		grep -v '^ok ' "$log" | tail -30 | sed 's/^/   | /'
		fail=1
	fi
done

if [ "$cross" -eq 1 ]; then
	echo "== cross builds ($(go version | awk '{print $3}'), CGO_ENABLED=0)"
	for p in "${PLATFORMS[@]}"; do
		if out="$(CGO_ENABLED=0 GOOS="${p%/*}" GOARCH="${p#*/}" go build "${pkgs[@]}" 2>&1 &&
			CGO_ENABLED=0 GOOS="${p%/*}" GOARCH="${p#*/}" go vet "${pkgs[@]}" 2>&1)"; then
			echo "   ok: $p"
		else
			echo "   FAIL: $p"
			printf '%s\n' "$out" | tail -10 | sed 's/^/   | /'
			fail=1
		fi
	done
fi

if [ "$fail" -eq 0 ]; then echo "GO FLOOR PASSED (go $floor)"; else echo "GO FLOOR FAILED"; exit 1; fi
