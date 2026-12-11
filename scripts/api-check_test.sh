#!/usr/bin/env bash
#
# scripts/api-check_test.sh — deterministic tests for scripts/api-check.sh.
# It builds a throwaway git repository with a `kit` and a `drivers/redis`
# module (standard library only, so nothing is downloaded), changes their
# exported API in a commit on top of a base commit, and checks what the check
# says. The real repository is never touched. It runs as a stage of
# scripts/gate.sh.
#
# apidiff is built by scripts/install-tools.sh. Offline and uncached, the tests
# print SKIPPED and carry on locally; with CI=true they fail.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

# shellcheck source=../tools/versions.env
. "$ROOT/tools/versions.env"
export GOTOOLCHAIN="${GOTOOLCHAIN:-go$GO_VERSION}"
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.com GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.com

if out="$(bash "$ROOT/scripts/install-tools.sh" apidiff 2>/dev/null)"; then
	eval "$(printf '%s\n' "$out" | grep -E '^APIDIFF_BIN=/')"
	export APIDIFF_BIN
elif [ "${CI:-}" = "true" ]; then
	echo "FAIL: apidiff could not be installed in CI" >&2
	exit 1
else
	echo "SKIPPED: apidiff is not installed and could not be built (offline?); the API check tests need it, CI runs them"
	exit 0
fi

assert_contains() {
	local hay="$1" needle="$2" msg="$3"
	if ! grep -qF -- "$needle" <<<"$hay"; then
		echo "FAIL: $msg: expected '$needle' in output:" >&2
		printf '%s\n' "$hay" >&2
		exit 1
	fi
}

assert_not_contains() {
	local hay="$1" needle="$2" msg="$3"
	if grep -qF -- "$needle" <<<"$hay"; then
		echo "FAIL: $msg: did not expect '$needle' in output:" >&2
		printf '%s\n' "$hay" >&2
		exit 1
	fi
}

# check <repo> [args...]: run the copy of api-check.sh inside <repo>; sets RC and OUT.
check() {
	local repo="$1"
	shift
	RC=0
	OUT="$(cd "$repo" && bash scripts/api-check.sh "$@" 2>&1)" || RC=$?
}

expect_pass() {
	local msg="$1"
	if [ "$RC" -ne 0 ]; then
		echo "FAIL: $msg: expected the check to pass, got exit $RC:" >&2
		printf '%s\n' "$OUT" >&2
		exit 1
	fi
}

expect_fail() {
	local msg="$1"
	if [ "$RC" -eq 0 ]; then
		echo "FAIL: $msg: expected the check to fail, it passed:" >&2
		printf '%s\n' "$OUT" >&2
		exit 1
	fi
}

LANG_VERSION="${GO_VERSION%.*}.0"

# new_repo <dir>: a repository with a base commit tagged "base".
new_repo() {
	local d="$1"
	mkdir -p "$d/scripts" "$d/tools" "$d/kit/bus" "$d/kit/internal/x" "$d/drivers/redis"
	cp "$ROOT/scripts/api-check.sh" "$ROOT/scripts/modules.sh" "$ROOT/scripts/install-tools.sh" "$d/scripts/"
	cp "$ROOT/tools/versions.env" "$d/tools/"
	printf 'go %s\n\ntoolchain go%s\n\nuse (\n\t./drivers/redis\n\t./kit\n)\n' "$LANG_VERSION" "$GO_VERSION" >"$d/go.work"
	printf 'module example.test/kit\n\ngo %s\n' "$LANG_VERSION" >"$d/kit/go.mod"
	printf 'module example.test/drivers/redis\n\ngo %s\n\nrequire example.test/kit v0.0.0\n\nreplace example.test/kit => ../../kit\n' "$LANG_VERSION" >"$d/drivers/redis/go.mod"
	cat >"$d/kit/bus/bus.go" <<'GO'
// Package bus is the test kit's bus.
package bus

// Bus publishes events.
type Bus interface {
	Publish(topic string, data []byte) error
}

// Options configure a bus.
type Options struct {
	Name string
}

// ValidateName checks a name.
func ValidateName(kind, s string) error { return nil }

// Old is kept for the removal test.
func Old() {}
GO
	cat >"$d/kit/internal/x/x.go" <<'GO'
// Package x is internal: not part of the API.
package x

// Helper is internal.
func Helper(a int) int { return a }
GO
	cat >"$d/drivers/redis/redis.go" <<'GO'
// Package redis is the test driver.
package redis

// Driver is a driver.
type Driver struct{}

// Open opens a driver.
func Open(url string) (*Driver, error) { return &Driver{}, nil }
GO
	(cd "$d" && git init -q -b dev && git add -A && git commit -q -m base && git tag base)
}

commit() { (cd "$1" && git add -A && git commit -q -m "$2"); }

echo "== test 1: unchanged API, additions and internal changes pass"
R="$TMP/r1"
new_repo "$R"
check "$R" --base base
expect_pass "no change"
assert_contains "$OUT" "API CHECK PASSED" "no-change message"
cat >>"$R/kit/bus/bus.go" <<'GO'

// ValidateTopic checks a topic. Added: compatible.
func ValidateTopic(s string) error { return nil }
GO
sed -i 's/Name string/Name string\n\tPrefix string/' "$R/kit/bus/bus.go"
sed -i 's/func Helper(a int) int/func Helper(a, b int) int/' "$R/kit/internal/x/x.go"
commit "$R" "additions"
check "$R" --base base
expect_pass "additions and an internal change"
assert_contains "$OUT" "ValidateTopic" "additions are listed"
echo "OK"

echo "== test 2: a breaking change in kit fails and names the change"
R="$TMP/r2"
new_repo "$R"
sed -i 's/func ValidateName(kind, s string) error/func ValidateName(kind string, s []byte) error/' "$R/kit/bus/bus.go"
commit "$R" "break"
check "$R" --base base
expect_fail "changed signature"
assert_contains "$OUT" "kit: ./bus.ValidateName: changed from func(string, string) error to func(string, []byte) error" "the break is named with its module"
assert_contains "$OUT" ".github/api-breaks.allow" "the way out is shown"
echo "OK"

echo "== test 3: a removal, a new interface method and a removed package fail; so does a break in a driver"
R="$TMP/r3"
new_repo "$R"
sed -i '/^\/\/ Old is kept/,$d' "$R/kit/bus/bus.go"
sed -i 's/Publish(topic string, data \[\]byte) error/Publish(topic string, data []byte) error\n\tClose() error/' "$R/kit/bus/bus.go"
sed -i 's/func Open(url string)/func Open(url string, opts int)/' "$R/drivers/redis/redis.go"
commit "$R" "breaks"
check "$R" --base base
expect_fail "several breaks"
assert_contains "$OUT" "kit: ./bus.Old: removed" "removed function"
assert_contains "$OUT" "kit: ./bus.Bus.Close: added" "new interface method"
assert_contains "$OUT" "drivers/redis: Open: changed" "driver break"
R="$TMP/r3b"
new_repo "$R"
git -C "$R" rm -rq kit/bus
commit "$R" "remove the package"
check "$R" --base base
expect_fail "removed package"
assert_contains "$OUT" "kit: package example.test/kit/bus: removed" "removed package"
echo "OK"

echo "== test 4: an allow file lets exactly the listed break through"
R="$TMP/r4"
new_repo "$R"
sed -i 's/func ValidateName(kind, s string) error/func ValidateName(kind string, s []byte) error/' "$R/kit/bus/bus.go"
sed -i 's/func Open(url string)/func Open(url string, opts int)/' "$R/drivers/redis/redis.go"
mkdir -p "$R/.github"
printf '# allowed\nkit | ./bus.ValidateName: changed from func(string, string) error to func(string, []byte) error | owner approved in #42\n' >"$R/.github/api-breaks.allow"
commit "$R" "break with an allow entry"
check "$R" --base base
expect_fail "the driver break is not listed"
assert_contains "$OUT" "[allowed: owner approved in #42]" "the allowed break is reported with its reason"
assert_contains "$OUT" "drivers/redis: Open: changed" "the unlisted break still blocks"
assert_not_contains "$OUT" "  - kit: ./bus.ValidateName" "the allowed break is not listed as blocking"
printf 'drivers/redis | Open: changed from func(string) (*Driver, error) to func(string, int) (*Driver, error) | owner approved in #42\n' >>"$R/.github/api-breaks.allow"
commit "$R" "allow the driver break too"
check "$R" --base base
expect_pass "both breaks are allowed"
assert_contains "$OUT" "allowed breaking changes" "allowed breaks are listed"
# An entry for the wrong module does not allow it.
printf 'drivers/redis | ./bus.ValidateName: changed from func(string, string) error to func(string, []byte) error | wrong module\n' >"$R/.github/api-breaks.allow"
check "$R" --base base
expect_fail "an entry for another module allows nothing"
echo "OK"

echo "== test 5: an allow entry without a reason, or a malformed line, is an error"
R="$TMP/r5"
new_repo "$R"
sed -i 's/func ValidateName(kind, s string) error/func ValidateName(kind string, s []byte) error/' "$R/kit/bus/bus.go"
mkdir -p "$R/.github"
printf 'kit | ./bus.ValidateName: changed from func(string, string) error to func(string, []byte) error |\n' >"$R/.github/api-breaks.allow"
check "$R" --base base
expect_fail "no reason"
assert_contains "$OUT" "expected '<module> | <change> | <reason>'" "malformed entry is explained"
printf 'kit ./bus.ValidateName\n' >"$R/.github/api-breaks.allow"
check "$R" --base base
expect_fail "malformed line"
echo "OK"

echo "== test 6: a stale allow entry is a note, not a failure; an unknown base fails"
R="$TMP/r6"
new_repo "$R"
mkdir -p "$R/.github"
printf 'kit | ./bus.Gone: removed | long ago\n' >"$R/.github/api-breaks.allow"
check "$R" --base base
expect_pass "stale entry"
assert_contains "$OUT" "no longer matches a break" "stale entry noted"
check "$R" --base no-such-ref
expect_fail "unknown base"
assert_contains "$OUT" "is not a commit" "unknown base explained"
echo "OK"

echo "== test 7: a module that no longer loads is an error, never a pass"
R="$TMP/r7"
new_repo "$R"
printf 'package bus\n\nfunc broken( {\n' >"$R/kit/bus/broken.go"
commit "$R" "syntax error"
check "$R" --base base
expect_fail "unloadable module"
assert_contains "$OUT" "could not load" "load failure explained"
echo "OK"

echo "== test 8: a new library module and a removed one"
R="$TMP/r8"
new_repo "$R"
mkdir -p "$R/drivers/mongo"
printf 'module example.test/drivers/mongo\n\ngo %s\n' "$LANG_VERSION" >"$R/drivers/mongo/go.mod"
printf '// Package mongo is new.\npackage mongo\n\n// Open opens.\nfunc Open() {}\n' >"$R/drivers/mongo/mongo.go"
sed -i 's#\t./drivers/redis#\t./drivers/mongo\n\t./drivers/redis#' "$R/go.work"
commit "$R" "new module"
check "$R" --base base
expect_pass "new module"
assert_contains "$OUT" "drivers/mongo: new module, nothing to compare" "new module skipped"
R="$TMP/r8b"
new_repo "$R"
git -C "$R" rm -rq drivers/redis
sed -i '/drivers\/redis/d' "$R/go.work"
commit "$R" "remove the module"
check "$R" --base base
expect_fail "removed module"
assert_contains "$OUT" "drivers/redis: module removed" "removed module"
echo "OK"

echo "ALL api-check TESTS PASSED"
