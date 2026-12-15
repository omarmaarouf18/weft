#!/usr/bin/env bash
#
# scripts/gate.sh — the full local gate (`make check`). CI runs the same
# stages through the same scripts.
#
# Stages: versions, gofmt, go.mod tidiness, build + vet, tests (-race),
# weft smoke, release dry run, go-upgrade and api-check script tests, gosec, govulncheck,
# gitleaks, actionlint and compose validation (the last two when those tools are
# installed locally; CI always has them).
#
# A pass records a stamp for the exact tree checked (scripts/gate-stamp.sh);
# `make commit` and the pre-commit hook refuse commits without one.
#
# Tools: GOSEC_BIN / GOVULNCHECK_BIN / GITLEAKS_BIN from the environment when
# they point at executables, otherwise scripts/install-tools.sh builds the
# pinned versions. There is no switch to skip a stage.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
# shellcheck source=../tools/versions.env
. tools/versions.env
export GOTOOLCHAIN="${GOTOOLCHAIN:-go$GO_VERSION}"

STAMP_TREE=""
if git rev-parse --git-dir >/dev/null 2>&1; then
	STAMP_TREE="$(bash scripts/gate-stamp.sh tree)"
fi
mapfile -t MODULES < <(bash scripts/modules.sh)
FAILED=()
T0=$EPOCHREALTIME

stage() { # stage <name> <command...>
	local name="$1" t=$EPOCHREALTIME rc=0
	shift
	echo "== $name"
	"$@" || rc=$?
	awk -v a="$t" -v b="$EPOCHREALTIME" -v n="$name" 'BEGIN { printf "[timing] %s %.1fs\n", n, b - a }'
	if [ "$rc" -ne 0 ]; then
		echo "!! $name FAILED"
		FAILED+=("$name")
	fi
}

gofmt_check() {
	local bad
	bad="$(gofmt -l $(printf '%s ' "${MODULES[@]}"))"
	[ -z "$bad" ] || { echo "not gofmt-formatted (run: gofmt -w .):"; echo "$bad" | sed 's/^/  /'; return 1; }
}

# `go mod tidy -diff` needs every module in the build list, including test
# dependencies of dependencies. Offline, a missing download is reported as a
# warning locally; CI (CI=true) has the network and blocks on any failure.
tidy_check() {
	local m rc=0 out
	for m in "${MODULES[@]}"; do
		out="$(cd "$m" && GOWORK=off go mod tidy -diff 2>&1)" && continue
		if [ "${CI:-}" != "true" ] && ! grep -qE '^[-+]' <<<"$out" && grep -qE 'reading file|dial tcp|no such host|Forbidden|proxy' <<<"$out"; then
			echo "  WARNING $m: tidiness not verifiable offline (module downloads unavailable); CI checks it"
			continue
		fi
		echo "  $m: go.mod/go.sum not tidy (cd $m && GOWORK=off go mod tidy):"
		grep -E '^[-+]' <<<"$out" | head -20 | sed 's/^/    /'
		rc=1
	done
	return "$rc"
}

build_vet() {
	local pkgs=()
	for m in "${MODULES[@]}"; do pkgs+=("./$m/..."); done
	go build "${pkgs[@]}" && go vet "${pkgs[@]}" || return 1
	# The same code without gRPC (-tags nogrpc): the kit must still build, and every service in
	# the workspace except those that call GRPC or Dial must build too (none does today).
	go build -tags nogrpc "${pkgs[@]}" && go vet -tags nogrpc "${pkgs[@]}"
}

tests() {
	local pkgs=()
	for m in "${MODULES[@]}"; do pkgs+=("./$m/..."); done
	go test -race -count=1 "${pkgs[@]}" || return 1
	go test -race -count=1 -tags nogrpc ./kit/service/...
}

# The generator must keep producing a service that compiles and passes its
# own tests. It runs in a throwaway copy of the repository.
weft_smoke() {
	local tmp rc=0
	tmp="$(mktemp -d)"
	if git rev-parse --git-dir >/dev/null 2>&1; then
		git ls-files -z --cached --others --exclude-standard | xargs -0 cp --parents -t "$tmp"
	else
		cp -r "$ROOT"/. "$tmp"/
	fi
	(cd "$tmp" && go run ./tools/weft new service gate-smoke >/dev/null &&
		! gofmt -l services/gate-smoke | grep . && go vet ./services/gate-smoke/ && go test -count=1 ./services/gate-smoke/) || rc=$?
	[ "$rc" -ne 0 ] || weft_standalone_smoke "$tmp" || rc=$?
	rm -rf "$tmp"
	return "$rc"
}

# Outside the repository weft creates a module of its own that requires
# released kit and drivers. Here they are pointed at this checkout with
# replace directives, so the template is built against the code it will be
# released with. scripts/consumer-test.sh covers the real install.
weft_standalone_smoke() {
	local repo="$1" out rc=0 m
	out="$(mktemp -d)"
	(cd "$repo/tools/weft" && go build -o "$out/weft" .) || rc=$?
	if [ "$rc" -eq 0 ]; then
		(cd "$out" && ./weft new service gate-standalone --weft-version v1.0.0 >/dev/null &&
			cd gate-standalone && ! grep -q replace go.mod &&
			for m in kit drivers/mongo drivers/redis; do
				go mod edit -replace "github.com/omarmaarouf18/weft/$m=$repo/$m" || exit 1
			done &&
			GOWORK=off GOFLAGS=-mod=mod go mod tidy && ! gofmt -l . | grep . &&
			GOWORK=off go vet ./... && GOWORK=off go test -count=1 ./...) || rc=$?
	fi
	rm -rf "$out"
	return "$rc"
}

load_tools() {
	if [ -x "${GOSEC_BIN:-}" ] && [ -x "${GOVULNCHECK_BIN:-}" ] && [ -x "${GITLEAKS_BIN:-}" ]; then
		return 0
	fi
	local out
	out="$(bash scripts/install-tools.sh)" || return 1
	eval "$(printf '%s\n' "$out" | grep -E '^[A-Z_]+_BIN=/')"
	export GOSEC_BIN GOVULNCHECK_BIN GITLEAKS_BIN
}

gosec_all() {
	local m rc=0
	for m in "${MODULES[@]}"; do
		(cd "$m" && "$GOSEC_BIN" -quiet -fmt text ./...) || { echo "  gosec findings in $m"; rc=1; }
	done
	return "$rc"
}

vuln_all() {
	local m rc=0
	for m in "${MODULES[@]}"; do bash scripts/govulncheck-module.sh "$m" || rc=1; done
	return "$rc"
}

secrets() {
	local base=""
	for b in origin/dev dev origin/main main; do
		if git rev-parse -q --verify "$b" >/dev/null && [ "$(git rev-parse "$b")" != "$(git rev-parse HEAD 2>/dev/null)" ]; then
			base="$b"
			break
		fi
	done
	bash scripts/gitleaks-scan.sh worktree "$base"
}

optional() { # optional <tool> <stage> <command...>: CI installs every tool
	local tool="$1" name="$2"
	shift 2
	if command -v "$tool" >/dev/null 2>&1; then
		stage "$name" "$@"
	else
		echo "== $name: skipped ($tool not installed here; CI runs it)"
	fi
}

stage versions bash scripts/check-versions.sh
stage gofmt gofmt_check
stage tidy tidy_check
stage build-vet build_vet
stage test tests
stage weft-smoke weft_smoke
# Release mechanics (tags, driver requirements, refusals) in a throwaway clone;
# the consumer step needs the module proxy and runs through `make release-dry-run`.
# The rehearsal prints the refusals it provokes on purpose, so its output is
# shown only when it fails.
release_dry_run() {
	local log rc=0
	log="$(mktemp)"
	bash scripts/release-dry-run.sh --no-consumer >"$log" 2>&1 || rc=$?
	if [ "$rc" -ne 0 ]; then cat "$log"; else tail -1 "$log"; fi
	rm -f "$log"
	return "$rc"
}
stage release-dry-run release_dry_run
stage go-upgrade-tests bash scripts/go-upgrade_test.sh
# The API compatibility check itself runs against a pull request's base (the
# "API compatibility" job in ci.yml, `make api-check` locally); here only its
# script is tested.
stage api-check-tests bash scripts/api-check_test.sh
stage tools load_tools
if [ -n "${GOSEC_BIN:-}" ]; then
	stage gosec gosec_all
	stage govulncheck vuln_all
	stage gitleaks secrets
fi
optional actionlint actionlint actionlint
optional docker compose-validate bash scripts/compose-validate.sh

awk -v a="$T0" -v b="$EPOCHREALTIME" 'BEGIN { printf "[timing] total %.1fs\n", b - a }'
if [ "${#FAILED[@]}" -gt 0 ]; then
	echo "GATE FAILED: ${FAILED[*]}"
	exit 1
fi
if [ -n "$STAMP_TREE" ]; then
	if [ "$(bash scripts/gate-stamp.sh tree)" = "$STAMP_TREE" ]; then
		bash scripts/gate-stamp.sh write "$STAMP_TREE"
	else
		echo "note: files changed while the gate ran; no stamp written (run make check again)"
	fi
fi
echo "GATE PASSED"
