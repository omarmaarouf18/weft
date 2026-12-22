#!/usr/bin/env bash
#
# scripts/release-dry-run.sh [--no-consumer] — rehearse a release (make release-dry-run).
#
# Copies the current working tree (tracked and untracked files, so uncommitted
# script changes are tested) into a throwaway repository with a local bare
# `origin`, then runs the real scripts/kit-version.sh and scripts/release.sh
# through three releases and prints the tags and go.mod requirements they
# produce. Nothing in the real repository or on GitHub is touched.
#
#   1. refusals: placeholder requirements, a v2 tag without /v2 paths;
#   2. v1.0.0-rc.1, then v1.0.0: make kit-version, tidy and build the modules,
#      commit, release: every library module and tools/weft tagged, the drivers and the
#      applications move from the placeholder to the rc and then to v1.0.0; the rc
#      leaves main where it was, v1.0.0 moves it; a beta is refused;
#   3. v1.0.1, a patch release that does not touch the drivers: allowed, and
#      the drivers keep requiring kit v1.0.0 (the lowest policy);
#   4. refusals: a requirement newer than the release, a pre-release in a
#      stable release, a kit tag that does not exist;
#   5. consumer resolution (skipped with --no-consumer, needs the Go module
#      proxy for third-party dependencies): a new module that runs `go get`
#      for each tagged module resolves and builds, drivers/<name>@v1.0.1
#      pulls kit v1.0.0, not v1.0.1, and go install tools/weft@v1.0.1
#      generates a service that requires kit v1.0.1 and builds.
#
# The full gate is not run here: the rehearsal writes a stamp for the temp
# repository by hand. It tests the release mechanics, not the code.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
consumer=1
[ "${1:-}" = "--no-consumer" ] && consumer=0
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE # set when a git hook runs the gate
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null GIT_TERMINAL_PROMPT=0

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
REPO="$WORK/repo"
BARE="$WORK/origin.git"
KIT=github.com/omarmaarouf18/weft/kit
fail=0
step() { printf '\n== %s\n' "$*"; }
ok() { printf '   ok: %s\n' "$*"; }
bad() { printf '   FAIL: %s\n' "$*"; fail=1; }

step "temporary clone with a local bare remote ($WORK)"
git init -q --bare -b main "$BARE"
mkdir "$REPO"
# Files in the working tree (tracked or not, ignored ones excluded); a tracked file deleted but not yet staged is skipped.
(cd "$ROOT" && git ls-files -co --exclude-standard -z | while IFS= read -r -d '' f; do [ -e "$f" ] && printf '%s\0' "$f"; done | tar --null -T - -cf -) | tar -xf - -C "$REPO"
cd "$REPO"
# The rehearsal is of the FIRST release, so it starts from the placeholder kit requirements that
# a tree has before `make kit-version`. The tree being checked may already be past that (the
# release-prep commit applies kit-version); put every module back to the placeholder in the clone.
for m in $(bash scripts/modules.sh | grep -v '^kit$'); do
	(cd "$m" && GOWORK=off go mod edit -json | jq -e --arg p "$KIT" '.Require[]?|select(.Path==$p)' >/dev/null \
		&& GOWORK=off go mod edit -require="$KIT@v0.0.0") || true
done
git init -q -b dev
git config user.name "release dry run"
git config user.email "dry-run@example.invalid"
git remote add origin "$BARE"
git add -A
git commit -q -m "dry run baseline"
git push -q origin dev

stamp() { bash scripts/gate-stamp.sh write "$(bash scripts/gate-stamp.sh tree)" >/dev/null; }
changelog() { printf '\n## %s\n\n- dry run\n' "$1" >>CHANGELOG.md; }
commit_all() { git add -A && git commit -q -m "$1" && git push -q origin dev && stamp; }
# expect_blocked <label> <command...>: the command must fail and say BLOCKED.
expect_blocked() {
	local label="$1" out rc=0
	shift
	out="$("$@" 2>&1)" || rc=$?
	if [ "$rc" -ne 0 ] && grep -q BLOCKED <<<"$out"; then ok "$label"; sed 's/^/        /' <<<"$out" | head -4
	else bad "$label (exit $rc): $out"; fi
}
requires() { # requires: print each library module's kit requirement
	local m
	for m in $(bash scripts/modules.sh --libs | grep '^drivers/'); do
		printf '   %-16s requires kit %s\n' "$m" "$(cd "$m" && GOWORK=off go mod edit -json | jq -r --arg p "$KIT" '.Require[]|select(.Path==$p)|.Version')"
	done
}

step "1. refusals before anything is prepared"
changelog v1.0.0
commit_all "changelog v1.0.0"
expect_blocked "placeholder requirements are refused" bash scripts/release.sh v1.0.0
expect_blocked "v2 without /v2 module paths is refused" bash scripts/release.sh v2.0.0

# tidy_and_build: what `make check` (tidy, build) would say about the tree after
# kit-version. Offline, a module that cannot be downloaded is a warning, as in
# scripts/gate.sh; any real go.mod/go.sum difference or build error fails.
tidy_and_build() {
	local m out rc=0
	for m in $(bash scripts/modules.sh); do
		if out="$(cd "$m" && GOWORK=off go mod tidy -diff 2>&1)"; then continue; fi
		if ! grep -qE '^[-+]' <<<"$out" && grep -qE 'reading file|dial tcp|no such host|Forbidden|proxy' <<<"$out"; then
			echo "   WARNING $m: tidiness not verifiable offline"
			continue
		fi
		bad "$m is not tidy after kit-version: $(grep -E '^[-+]' <<<"$out" | head -3 | tr '\n' ' ')"
		rc=1
	done
	if out="$(cd services && GOWORK=off go build ./... 2>&1)"; then :; elif grep -qE 'dial tcp|no such host|Forbidden|proxy' <<<"$out"; then
		echo "   WARNING services: not buildable offline"
	else bad "services does not build after kit-version: $out"; rc=1; fi
	[ "$rc" -eq 0 ] && ok "every module is tidy and services builds with GOWORK=off"
	return 0
}
app_requirement() { (cd "$1" && GOWORK=off go mod edit -json | jq -r --arg p "$KIT" '.Require[]|select(.Path==$p)|.Version'); }

step "2. first release through a release candidate: v1.0.0-rc.1, then v1.0.0"
changelog v1.0.0-rc.1
commit_all "changelog v1.0.0-rc.1"
bash scripts/kit-version.sh v1.0.0-rc.1
tidy_and_build
commit_all "kit-version v1.0.0-rc.1"
expect_blocked "a beta is not cut here" bash scripts/release.sh v1.0.0-beta.1
bash scripts/release.sh v1.0.0-rc.1 >/dev/null
echo "-- after the release candidate:"
if [ -z "$(git ls-remote origin refs/heads/main)" ]; then ok "main was not moved by the release candidate"; else bad "the release candidate moved main"; fi
if [ -n "$(git ls-remote --tags origin refs/tags/v1.0.0-rc.1)" ] && [ -n "$(git ls-remote --tags origin refs/tags/kit/v1.0.0-rc.1)" ]; then ok "the release candidate tags exist"; else bad "the release candidate tags are missing"; fi
requires
bash scripts/kit-version.sh v1.0.0
tidy_and_build
for m in services examples/orders ports/saas-chat ports/saas-notification ports/saas-gateway ports/saas-auth ports/saas-user; do
	[ "$(app_requirement "$m")" = v1.0.0 ] && ok "$m requires kit v1.0.0" || bad "$m requires kit $(app_requirement "$m"), want v1.0.0"
done
commit_all "kit-version v1.0.0"
bash scripts/release.sh v1.0.0
if [ "$(git ls-remote origin refs/heads/main | cut -f1)" = "$(git rev-parse HEAD)" ]; then ok "main moved to dev with the stable release"; else bad "the stable release did not move main"; fi
echo "-- remote tags:"
git ls-remote --tags origin | sed 's#.*refs/tags/#   #;/\^{}/d'
requires

step "3. patch release v1.0.1 that does not touch the drivers"
echo "// dry run change" >>kit/config/config.go
changelog v1.0.1
commit_all "kit patch"
bash scripts/kit-version.sh v1.0.1
bash scripts/release.sh v1.0.1
echo "-- remote tags:"
git ls-remote --tags origin | sed 's#.*refs/tags/#   #;/\^{}/d'
requires
for m in $(bash scripts/modules.sh --libs | grep '^drivers/'); do
	r="$(cd "$m" && GOWORK=off go mod edit -json | jq -r --arg p "$KIT" '.Require[]|select(.Path==$p)|.Version')"
	[ "$r" = v1.0.0 ] && ok "$m kept kit v1.0.0 on the v1.0.1 release" || bad "$m requires kit $r after the patch release"
done

step "4. refusals for a bad requirement"
git checkout -q dev
changelog v1.0.2
commit_all "changelog v1.0.2"
bash scripts/kit-version.sh v1.0.3 redis >/dev/null
commit_all "redis requires v1.0.3"
expect_blocked "a requirement newer than the release" bash scripts/release.sh v1.0.2
git revert --no-edit HEAD >/dev/null && git push -q origin dev && stamp
(cd drivers/redis && GOWORK=off go mod edit -require="$KIT@v1.0.2-rc.1")
commit_all "redis requires a pre-release"
expect_blocked "a pre-release kit in a stable release" bash scripts/release.sh v1.0.2
git revert --no-edit HEAD >/dev/null && git push -q origin dev && stamp
(cd drivers/redis && GOWORK=off go mod edit -require="$KIT@v0.9.0")
commit_all "redis requires a kit tag that does not exist"
expect_blocked "a kit tag that does not exist" bash scripts/release.sh v1.0.2
git revert --no-edit HEAD >/dev/null && git push -q origin dev && stamp
if bash scripts/release.sh v1.0.2 >/dev/null 2>&1; then ok "the reverted tree releases v1.0.2"; else bad "the reverted tree should release"; fi

if [ "$consumer" -eq 1 ]; then
	step "5. a consumer outside the repository resolves the tags"
	cat >"$WORK/gitconfig" <<EOF
[url "file://$BARE"]
	insteadOf = https://github.com/omarmaarouf18/weft
[protocol "file"]
	allow = always
EOF
	# shellcheck source=../tools/versions.env
	. "$ROOT/tools/versions.env"
	cenv=(env GIT_CONFIG_GLOBAL="$WORK/gitconfig" GOWORK=off GOFLAGS=-mod=mod GOTOOLCHAIN="go$GO_VERSION"
		GOPRIVATE='github.com/omarmaarouf18/weft/*' GONOSUMDB='github.com/omarmaarouf18/weft/*')
	consume() { # consume <name> <module@version>...: fresh module, go get, build everything fetched
		local name="$1" a
		shift
		mkdir -p "$WORK/consumer/$name" && cd "$WORK/consumer/$name"
		"${cenv[@]}" go mod init example.invalid/consumer >/dev/null 2>&1
		for a in "$@"; do "${cenv[@]}" go get "$a" >/dev/null 2>"$WORK/get.err" || { bad "go get $a: $(tail -3 "$WORK/get.err")"; return; }; done
		for a in "$@"; do "${cenv[@]}" go build "${a%@*}/..." >/dev/null 2>"$WORK/build.err" || { bad "go build ${a%@*}: $(tail -3 "$WORK/build.err")"; return; }; done
		KITV="$("${cenv[@]}" go list -m -f '{{.Version}}' "$KIT")"
		printf '   %-12s kit resolved to %s\n' "$name" "$KITV"
	}
	consume redis-only "github.com/omarmaarouf18/weft/drivers/redis@v1.0.1"
	[ "${KITV:-}" = v1.0.0 ] && ok "drivers/redis@v1.0.1 pulled kit v1.0.0, not v1.0.1" || bad "drivers/redis@v1.0.1 should resolve kit v1.0.0"
	consume all-v1.0.1 "$KIT@v1.0.1" \
		"github.com/omarmaarouf18/weft/drivers/redis@v1.0.1" \
		"github.com/omarmaarouf18/weft/drivers/mongo@v1.0.1" \
		"github.com/omarmaarouf18/weft/drivers/otlp@v1.0.1"
	[ "${KITV:-}" = v1.0.1 ] && ok "asking for kit@v1.0.1 explicitly resolves kit v1.0.1" || bad "kit@v1.0.1 should resolve kit v1.0.1"
	consume first-release "github.com/omarmaarouf18/weft/drivers/mongo@v1.0.0" "github.com/omarmaarouf18/weft/drivers/otlp@v1.0.0"

	# The CLI is tagged with the libraries: go install it from the tag and
	# let it generate a service that requires the same release.
	mkdir -p "$WORK/consumer/cli"
	if (cd "$WORK/consumer/cli" && "${cenv[@]}" GOFLAGS= GOBIN="$WORK/bin" go install github.com/omarmaarouf18/weft/tools/weft@v1.0.1) 2>"$WORK/get.err"; then
		ok "go install tools/weft@v1.0.1"
		[ "$("$WORK/bin/weft" version | head -1)" = "weft v1.0.1" ] && ok "weft version says v1.0.1" || bad "weft version: $("$WORK/bin/weft" version | head -1)"
		if (cd "$WORK/consumer/cli" && "$WORK/bin/weft" new service billing >/dev/null &&
			cd billing && grep -q "^	$KIT v1.0.1$" go.mod && ! grep -q '^replace' go.mod &&
			"${cenv[@]}" go mod tidy >/dev/null 2>"$WORK/get.err" && "${cenv[@]}" go build ./... 2>"$WORK/get.err"); then
			ok "weft new service requires kit v1.0.1 and builds outside the repository"
		else
			bad "the service weft@v1.0.1 generated: $(tail -3 "$WORK/get.err")"
		fi
	else
		bad "go install tools/weft@v1.0.1: $(tail -3 "$WORK/get.err")"
	fi
fi

echo
if [ "$fail" -eq 0 ]; then echo "RELEASE DRY RUN PASSED"; else echo "RELEASE DRY RUN FAILED"; exit 1; fi
