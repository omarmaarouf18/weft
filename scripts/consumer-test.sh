#!/usr/bin/env bash
#
# scripts/consumer-test.sh — clean-room consumer test (issue #25).
#
#   consumer-test.sh <version>      tag mode: a released tag (v1.0.0, v1.0.0-rc.1)
#   consumer-test.sh --ref <ref>    ref mode: a commit, branch or tag of the
#                                   upstream repository (a release pre-flight,
#                                   or a nightly run against dev)
#   options: --keep   keep the scratch directory (printed at the end)
#
# Proves that someone outside this repository can `go get` the library modules
# and build a service, which the workspace (go.work, replace directives) hides:
#
#   1. each library module alone, in its own fresh module outside the
#      workspace: kit, then every driver. A driver alone pulls the kit version
#      it requires (its floor, docs/WORKFLOW.md "Module versions" rule 4), so
#      this proves the driver compiles against that floor. Tag mode also checks
#      that the resolved kit is exactly the one the driver's go.mod names;
#   2. a minimal service in a fresh module that requires every library module
#      at the version under test: go build, go vet, go test, then run the
#      binary (-check-env, /healthz, -healthcheck, a route);
#   3. the weft CLI: go install tools/weft at the version under test, then
#      `weft new service` in an empty directory. Tag mode checks that the
#      generated go.mod requires kit and the drivers at that same version
#      with no replace directive, and builds and tests it as generated.
#
# Tag mode is the real proof: public Go module proxy, checksum database,
# no replace directives, nothing local. Run it against a tag that exists.
#
# Ref mode resolves each module at the commit (a pseudo-version) and fetches
# the repository directly (GOPRIVATE for the weft modules; third-party
# dependencies still come from the proxy). The kit requirement a driver names
# may not exist as a tag yet: the v0.0.0 placeholder before the first release,
# or the version being released by the release PR. Ref mode then maps that
# version to the kit at the same commit with a consumer-side replace, and says
# so. Everything else is checked for real, so a driver that needs a kit API
# newer than its floor still fails once the floor is a real tag.
#
# Needs: go (tools/versions.env), jq, curl, network. Runs outside the
# workspace: the scratch module lives in a mktemp directory and GOWORK=off.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=semver.sh
. "$ROOT/scripts/semver.sh"
# shellcheck source=../tools/versions.env
. "$ROOT/tools/versions.env"

REPO="${WEFT_REPO:-github.com/omarmaarouf18/weft}"
KIT="$REPO/kit"
# A fresh tag can take a short while to reach the module proxy.
RETRIES="${CONSUMER_TEST_RETRIES:-6}"
RETRY_SLEEP="${CONSUMER_TEST_RETRY_SLEEP:-20}"
USAGE="usage: scripts/consumer-test.sh [--keep] <vX.Y.Z[-pre]> | --ref <commit|branch|tag>"

mode="" target="" keep=0
while [ $# -gt 0 ]; do
	case "$1" in
	--keep) keep=1 ;;
	--ref)
		mode=ref
		target="${2:-}"
		[ -n "$target" ] || { echo "$USAGE"; exit 2; }
		shift
		;;
	-h | --help) echo "$USAGE"; exit 0 ;;
	-*) echo "$USAGE"; exit 2 ;;
	*)
		[ -z "$mode" ] || { echo "$USAGE"; exit 2; }
		mode=tag
		target="$1"
		;;
	esac
	shift
done
[ -n "$mode" ] || { echo "$USAGE"; exit 2; }
if [ "$mode" = tag ]; then
	semver_valid "$target" || { echo "ERROR: '$target' is not a version tag"; echo "$USAGE"; exit 2; }
fi
for tool in go jq curl; do
	command -v "$tool" >/dev/null || { echo "ERROR: $tool is required"; exit 1; }
done

mapfile -t LIBS < <(bash "$ROOT/scripts/modules.sh" --libs)
[ "${#LIBS[@]}" -gt 0 ] || { echo "ERROR: no library modules found"; exit 1; }

WORK="$(mktemp -d "${TMPDIR:-/tmp}/weft-consumer.XXXXXX")"
cleanup() {
	if [ "$keep" -eq 1 ]; then echo "scratch directory kept: $WORK"; else rm -rf "$WORK"; fi
}
SRV_PID=""
trap '[ -z "$SRV_PID" ] || kill "$SRV_PID" 2>/dev/null || true; cleanup' EXIT

# The consumer has no go.work and no replace directives of its own, and the
# toolchain is the one the repository pins (tools/versions.env).
export GOWORK=off GOTOOLCHAIN="go$GO_VERSION" GOFLAGS=-mod=mod
if [ "$mode" = ref ]; then
	export GOPRIVATE="$REPO/*" GONOSUMDB="$REPO/*"
fi
# Tag mode adds nothing: the module proxy and checksum database a consumer has,
# plus whatever GOPROXY, GOPRIVATE and git configuration the caller sets (the
# release rehearsal below points the repository at a local bare remote).

LOG="$WORK/step.log" # stdout of the last run/retry; stderr goes to $LOG.err
fails=0
step() { printf '\n== %s\n' "$*"; }
ok() { printf '   ok: %s\n' "$*"; }
bad() { printf '   FAIL: %s\n' "$*"; fails=$((fails + 1)); }

# run <description> <command...>: run quietly; on failure show the tail of the
# output and return 1.
run() {
	local desc="$1"
	shift
	if "$@" >"$LOG" 2>"$LOG.err"; then
		return 0
	fi
	echo "   command failed: $desc"
	cat "$LOG" "$LOG.err" | sed 's/^/   | /' | tail -25
	return 1
}

# retry <description> <command...>: run, repeating while the module proxy may
# still be catching up with a fresh tag.
retry() {
	local desc="$1" i=1
	shift
	until "$@" >"$LOG" 2>"$LOG.err"; do
		if [ "$i" -ge "$RETRIES" ]; then
			echo "   command failed after $i attempt(s): $desc"
			cat "$LOG" "$LOG.err" | sed 's/^/   | /' | tail -25
			return 1
		fi
		echo "   attempt $i failed, retrying in ${RETRY_SLEEP}s: $desc"
		sleep "$RETRY_SLEEP"
		i=$((i + 1))
	done
}

# newmod <name>: a fresh module directory outside the repository; cd into it.
newmod() {
	mkdir -p "$WORK/$1" && cd "$WORK/$1"
	go mod init "example.invalid/$1" >/dev/null 2>&1
}

# Ref mode: resolved pseudo-versions, filled by resolve_refs.
declare -A PSEUDO=()
resolve_refs() {
	local lib v
	newmod resolve
	for lib in "${LIBS[@]}"; do
		retry "resolve $REPO/$lib@$target" go list -m -f '{{.Version}}' "$REPO/$lib@$target" || return 1
		v="$(tr -d '[:space:]' <"$LOG")"
		[ -n "$v" ] || { echo "   could not resolve $lib at $target"; return 1; }
		PSEUDO[$lib]="$v"
		printf '   %-16s %s\n' "$lib" "$v"
	done
}

# require_libs <lib...>: make the current module require the named library
# modules at the version under test, the way a consumer would.
require_libs() {
	local lib v req gm
	if [ "$mode" = tag ]; then
		for lib in "$@"; do
			retry "go get $REPO/$lib@$target" go get "$REPO/$lib@$target" || return 1
		done
		return 0
	fi
	for lib in "$@"; do
		go mod edit -require="$REPO/$lib@${PSEUDO[$lib]}"
	done
	# A kit version named by a driver at this commit that is not a tag (yet)
	# cannot be fetched: map it to the kit at the same commit.
	for lib in "$@"; do
		case "$lib" in drivers/*) ;; *) continue ;; esac
		gm="$(go mod download -json "$REPO/$lib@${PSEUDO[$lib]}" 2>/dev/null | jq -r '.GoMod // empty')"
		[ -n "$gm" ] || { echo "   cannot download $lib@${PSEUDO[$lib]}"; return 1; }
		req="$(go mod edit -json "$gm" | jq -r --arg p "$KIT" '[.Require[]? | select(.Path == $p) | .Version][0] // empty')"
		[ -n "$req" ] || continue
		# Look the version up from a module that has no replace of its own.
		if (cd "$WORK/resolve" && go list -m -f '{{.Version}}' "$KIT@$req") >/dev/null 2>&1; then
			printf '   %s requires kit %s (an existing tag, used as is)\n' "$lib" "$req"
		else
			printf '   NOTE: %s requires kit %s, which is not a tag: replaced by %s\n' "$lib" "$req" "${PSEUDO[kit]}"
			go mod edit -require="$KIT@${PSEUDO[kit]}" -replace="$KIT@$req=$KIT@${PSEUDO[kit]}"
		fi
	done
}

# --- 0. what is under test ---------------------------------------------------
step "0. under test: $mode $target ($REPO)"
echo "   library modules: ${LIBS[*]}"
echo "   go: $(go version | awk '{print $3}') (pinned $GO_VERSION), GOWORK=off, scratch $WORK"
if [ "$mode" = ref ]; then
	resolve_refs || { echo "CONSUMER TEST FAILED: cannot resolve $target"; exit 1; }
fi

# --- 1. every library module on its own --------------------------------------
for lib in "${LIBS[@]}"; do
	step "1. $lib alone in a fresh module"
	name="alone-${lib//\//-}"
	newmod "$name"
	# The kit has no root package: import the one a service starts from.
	pkg="$REPO/$lib"
	[ "$lib" != kit ] || pkg="$KIT/service"
	printf 'package alone\n\nimport _ "%s"\n' "$pkg" >alone.go
	if ! { require_libs "$lib" &&
		run "go mod tidy" go mod tidy &&
		run "go build $REPO/$lib/..." go build "$REPO/$lib/..."; }; then
		bad "$lib does not install and build on its own"
		continue
	fi
	gotkit="$(go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' "$KIT")"
	ok "$lib builds; kit resolved to $gotkit"
	if [ "$mode" = tag ] && [ "$lib" != kit ]; then
		gm="$(go mod download -json "$REPO/$lib@$target" | jq -r '.GoMod')"
		floor="$(go mod edit -json "$gm" | jq -r --arg p "$KIT" '[.Require[]? | select(.Path == $p) | .Version][0] // empty')"
		if [ "$floor" = "$gotkit" ]; then
			ok "$lib resolved its own kit floor ($floor), nothing newer"
		else
			bad "$lib@$target requires kit $floor but a fresh module resolved kit $gotkit"
		fi
	fi
done

# --- 2. a minimal service that uses everything -------------------------------
step "2. a minimal service built from a fresh module"
newmod hello
cat >main.go <<EOF
// Command hello is the smallest weft service: one route, every driver
// optional (nothing configured means nothing is connected).
package main

import (
	"net/http"

	"$REPO/drivers/grpc"
	"$REPO/drivers/mongo"
	"$REPO/drivers/otlp"
	"$REPO/drivers/redis"
	"$KIT/service"
)

// Routes registers the service's routes.
func Routes(s *service.Service) error {
	s.HandleFunc("GET /hello", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("hello"))
	})
	return nil
}

func main() {
	service.Main("hello", Routes, service.With(redis.New(), mongo.New(), otlp.New(), grpc.New()))
}
EOF
cat >main_test.go <<EOF
package main

import (
	"io"
	"net/http"
	"testing"

	"$REPO/drivers/grpc"
	"$REPO/drivers/mongo"
	"$REPO/drivers/otlp"
	"$REPO/drivers/redis"
	"$KIT/obs"
	"$KIT/service"
)

func TestHelloServes(t *testing.T) {
	env := map[string]string{"APP_ENV": "test", "PORT": "0", "GRPC_PORT": "0", "ADMIN_PORT": "0"}
	s, err := service.New("hello",
		service.WithGetenv(func(k string) string { return env[k] }),
		service.WithRegistry(obs.NewRegistry()),
		service.With(redis.New(), mongo.New(), otlp.New(), grpc.New()))
	if err != nil {
		t.Fatal(err)
	}
	if err := Routes(s); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Shutdown(t.Context()) }()
	for path, want := range map[string]string{"/hello": "hello"} {
		resp, err := http.Get("http://" + s.Addr() + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(b) != want {
			t.Fatalf("GET %s = %d %q, want 200 %q", path, resp.StatusCode, b, want)
		}
	}
	resp, err := http.Get("http://" + s.Addr() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz = %d, want 200", resp.StatusCode)
	}
}
EOF
if ! { require_libs "${LIBS[@]}" &&
	run "go mod tidy" go mod tidy; }; then
	bad "the service module cannot resolve the library modules"
else
	ok "go get / tidy: kit $(go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' "$KIT")"
	run "go build" go build -o hello . && ok "go build" || bad "go build"
	run "go vet" go vet ./... && ok "go vet" || bad "go vet"
	run "go test" go test -race -count=1 ./... && ok "go test -race" || bad "go test -race"

	if [ -x hello ]; then
		port=$((20000 + RANDOM % 20000))
		export APP_ENV=local PORT="$port" GRPC_PORT=0 ADMIN_PORT=0
		if APP_ENV=local ./hello -check-env >"$LOG" 2>&1; then ok "./hello -check-env"; else bad "./hello -check-env: $(tail -2 "$LOG")"; fi
		./hello >"$WORK/hello.out" 2>&1 &
		SRV_PID=$!
		up=0
		for _ in $(seq 1 50); do
			curl -fsS "http://127.0.0.1:$port/healthz" >/dev/null 2>&1 && { up=1; break; }
			kill -0 "$SRV_PID" 2>/dev/null || break
			sleep 0.2
		done
		if [ "$up" -eq 1 ]; then
			ok "the binary serves /healthz"
			[ "$(curl -fsS "http://127.0.0.1:$port/hello" 2>/dev/null)" = hello ] && ok "the binary serves /hello" || bad "GET /hello did not answer hello"
			./hello -healthcheck >/dev/null 2>&1 && ok "./hello -healthcheck" || bad "./hello -healthcheck"
		else
			bad "the binary did not come up: $(tail -5 "$WORK/hello.out")"
		fi
		kill "$SRV_PID" 2>/dev/null || true
		wait "$SRV_PID" 2>/dev/null || true
		SRV_PID=""
	fi
fi

# --- 3. the weft CLI, installed and generating a service ---------------------
step "3. go install the weft CLI and generate a service outside the repository"
WEFT="$REPO/tools/weft"
mkdir -p "$WORK/bin" "$WORK/cli"
# go install pkg@version takes no -mod flag and ignores the current module.
if ! (cd "$WORK/cli" && retry "go install $WEFT@$target" env GOFLAGS= GOBIN="$WORK/bin" go install "$WEFT@$target"); then
	bad "go install $WEFT@$target"
else
	ok "go install $WEFT@$target"
	"$WORK/bin/weft" version >"$LOG" 2>&1 || true
	wv="$(sed -n '1s/^weft //p' "$LOG")"
	if [ "$mode" = tag ] && [ "$wv" != "$target" ]; then
		bad "weft version says '$wv', want $target"
	else
		ok "weft version: $wv"
	fi
	# Ref mode: the CLI's own pseudo-version is not the kit's, so the
	# generated requirements are pointed at the resolved library versions
	# below, the way require_libs does for the other steps.
	gen=(new service billing --module example.invalid/billing)
	[ "$mode" = tag ] || gen+=(--weft-version "${PSEUDO[kit]}")
	if ! (cd "$WORK/cli" && run "weft ${gen[*]}" "$WORK/bin/weft" "${gen[@]}"); then
		bad "weft new service in an empty directory"
	else
		cd "$WORK/cli/billing"
		if grep -q '^replace' go.mod; then bad "the generated go.mod has a replace directive"; else ok "no replace directive in the generated go.mod"; fi
		if [ "$mode" = tag ]; then
			miss=""
			for lib in kit drivers/mongo drivers/redis; do
				grep -qE "^[[:space:]]$REPO/$lib $target\$" go.mod || miss="$miss $lib"
			done
			[ -z "$miss" ] && ok "the generated go.mod requires kit and drivers at $target" || bad "the generated go.mod does not require$miss at $target"
			prep=true
		else
			prep="require_libs kit drivers/mongo drivers/redis"
		fi
		if ! { $prep && run "go mod tidy" go mod tidy; }; then
			bad "the generated service cannot resolve its requirements"
		else
			run "go build" go build ./... && ok "the generated service builds" || bad "the generated service does not build"
			run "go vet" go vet ./... && ok "go vet" || bad "go vet of the generated service"
			run "go test" go test -race -count=1 ./... && ok "its generated test passes" || bad "the generated service's test fails"
		fi
	fi
fi

echo
if [ "$fails" -eq 0 ]; then
	echo "CONSUMER TEST PASSED ($mode $target)"
else
	echo "CONSUMER TEST FAILED ($mode $target): $fails check(s) failed"
	exit 1
fi
