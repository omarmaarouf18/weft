#!/usr/bin/env bash
#
# scripts/go-upgrade_test.sh — deterministic tests for scripts/go-upgrade.sh
# and scripts/check-versions.sh. Runs in temporary copies of the repository
# and never changes the working tree. It runs as a stage of scripts/gate.sh, so
# it must not depend on which Go version tools/versions.env pins: every version
# below is derived from GO_VERSION. Stage logic of `run` is tested with a stub
# gate and a fake `go` (GO_UPGRADE_GO), so no extra toolchain is downloaded.
#
# benchstat is built by scripts/install-tools.sh. Offline and uncached, the
# tests that need it print SKIPPED and carry on locally; with CI=true they fail.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

# shellcheck source=../tools/versions.env
. "$ROOT/tools/versions.env"
CUR="$GO_VERSION"
IFS=. read -r MAJ MIN PAT <<<"$CUR"
V_OK="$MAJ.$MIN.$((PAT + 2))"       # old enough
V_RECENT="$MAJ.$MIN.$((PAT + 3))"   # too young
V_NODATE="$MAJ.$MIN.$((PAT + 4))"   # no Last-Modified: must be skipped, never accepted
V_APPLY="$MAJ.$MIN.$((PAT + 5))"
V_RC="go$MAJ.$((MIN + 1))rc1"

copy_repo() {
	local dst="$1"
	mkdir -p "$dst"
	(cd "$ROOT" && git ls-files -z --cached --others --exclude-standard | xargs -0 cp --parents -t "$dst")
}

assert_eq() {
	local got="$1" want="$2" msg="$3"
	if [ "$got" != "$want" ]; then
		echo "FAIL: $msg: got '$got', want '$want'" >&2
		exit 1
	fi
}

assert_contains() {
	local hay="$1" needle="$2" msg="$3"
	if ! grep -qF -- "$needle" <<<"$hay"; then
		echo "FAIL: $msg: expected '$needle' in output:" >&2
		printf '%s\n' "$hay" >&2
		exit 1
	fi
}

assert_fails() { # assert_fails <msg> <command...>
	local msg="$1"
	shift
	if "$@" >/dev/null 2>&1; then
		echo "FAIL: $msg" >&2
		exit 1
	fi
}

echo "== test 1: select (14-day rule, missing date, rc exclusion, forced, network errors)"
FIX="$TMP/fixtures"
mkdir -p "$FIX"
cat >"$FIX/dl.json" <<JSON
[
  {"version": "$V_RC", "stable": false},
  {"version": "go$V_NODATE", "stable": true},
  {"version": "go$V_RECENT", "stable": true},
  {"version": "go$V_OK", "stable": true},
  {"version": "go$CUR", "stable": true}
]
JSON
# 2026-12-07 00:00:00 UTC = 1796601600. V_RECENT is 3 days old, V_OK 27 days old,
# V_NODATE has no entry (no Last-Modified header).
cat >"$FIX/dates.json" <<JSON
{
  "$V_RECENT": "Fri, 04 Dec 2026 12:00:00 GMT",
  "$V_OK": "Tue, 10 Nov 2026 16:48:18 GMT"
}
JSON

out="$(GO_DL_JSON_FILE="$FIX/dl.json" GO_RELEASE_DATES_FILE="$FIX/dates.json" GO_UPGRADE_NOW_EPOCH=1796601600 bash "$ROOT/scripts/go-upgrade.sh" select)"
assert_contains "$out" "should_run=true" "select should run"
assert_contains "$out" "candidate=$V_OK" "select skips the rc, the undated and the 3d-old releases"

cat >"$FIX/dl_recent_only.json" <<JSON
[
  {"version": "go$V_RECENT", "stable": true},
  {"version": "go$V_NODATE", "stable": true},
  {"version": "go$CUR", "stable": true}
]
JSON
out="$(GO_DL_JSON_FILE="$FIX/dl_recent_only.json" GO_RELEASE_DATES_FILE="$FIX/dates.json" GO_UPGRADE_NOW_EPOCH=1796601600 bash "$ROOT/scripts/go-upgrade.sh" select)"
assert_contains "$out" "should_run=false" "select skips releases < 14 days old and releases without a date"

# A network error must fail the run, not look like "no upgrade needed".
net_down() { https_proxy=http://127.0.0.1:1 HTTPS_PROXY=http://127.0.0.1:1 no_proxy="" NO_PROXY="" "$@"; }
assert_fails "unreachable dl.google.com must fail discovery" \
	net_down env GO_DL_JSON_FILE="$FIX/dl.json" GO_UPGRADE_NOW_EPOCH=1796601600 bash "$ROOT/scripts/go-upgrade.sh" select
assert_fails "unreachable dl.google.com must fail a forced version" \
	net_down bash "$ROOT/scripts/go-upgrade.sh" select --version "$V_OK"

out="$(GO_SKIP_DOWNLOAD_CHECK=1 bash "$ROOT/scripts/go-upgrade.sh" select --version "$CUR")"
assert_contains "$out" "should_run=false" "forced same version should_run=false"
out="$(GO_SKIP_DOWNLOAD_CHECK=1 bash "$ROOT/scripts/go-upgrade.sh" select --version "$V_OK")"
assert_contains "$out" "should_run=true" "forced newer version should_run=true"
assert_contains "$out" "candidate=$V_OK" "forced candidate"
out="$(GO_SKIP_DOWNLOAD_CHECK=1 bash "$ROOT/scripts/go-upgrade.sh" select --version "go$V_OK")"
assert_contains "$out" "candidate=$V_OK" "forced version accepts a go prefix"

assert_fails "rc version must be rejected" env GO_SKIP_DOWNLOAD_CHECK=1 bash "$ROOT/scripts/go-upgrade.sh" select --version "${V_RC#go}"
assert_fails "downgrade must be rejected" env GO_SKIP_DOWNLOAD_CHECK=1 bash "$ROOT/scripts/go-upgrade.sh" select --version "$MAJ.$MIN.$((PAT - 1))"
assert_fails "non-ASCII digits must be rejected" env GO_SKIP_DOWNLOAD_CHECK=1 bash "$ROOT/scripts/go-upgrade.sh" select --version "$MAJ.$MIN.٩"
assert_fails "trailing text must be rejected" env GO_SKIP_DOWNLOAD_CHECK=1 bash "$ROOT/scripts/go-upgrade.sh" select --version "$V_OK;touch-x"
echo "OK"

echo "== test 2: apply + check-versions + library go directive untouched"
REPO_COPY="$TMP/repo-apply"
copy_repo "$REPO_COPY"
gofloor() { awk '/^go [0-9]/ {print $2; exit}' "$1"; }
kit_floor_before="$(gofloor "$REPO_COPY/kit/go.mod")"
declare -A floor_before
for m in kit drivers/redis drivers/mongo drivers/otlp; do floor_before[$m]="$(gofloor "$REPO_COPY/$m/go.mod")"; done

bash "$REPO_COPY/scripts/go-upgrade.sh" apply "$V_APPLY" >/dev/null
bash "$REPO_COPY/scripts/check-versions.sh" >/dev/null

for m in "${!floor_before[@]}"; do
	assert_eq "$(gofloor "$REPO_COPY/$m/go.mod")" "${floor_before[$m]}" "$m go directive preserved"
done
for m in kit drivers/redis drivers/mongo drivers/otlp services tools/weft examples/orders ports/saas-chat; do
	assert_eq "$(awk '/^toolchain / {print $2; exit}' "$REPO_COPY/$m/go.mod")" "go$V_APPLY" "$m toolchain updated"
done
assert_eq "$(awk '/^toolchain / {print $2; exit}' "$REPO_COPY/go.work")" "go$V_APPLY" "go.work toolchain updated"
assert_eq "$(gofloor "$REPO_COPY/go.work")" "$(gofloor "$ROOT/go.work")" "go.work go directive preserved"
assert_contains "$(cat "$REPO_COPY/Dockerfile")" "FROM golang:$V_APPLY " "Dockerfile updated"
assert_contains "$(cat "$REPO_COPY/.github/workflows/ci.yml")" "go-version: '$V_APPLY'" "ci.yml updated"
assert_contains "$(cat "$REPO_COPY/tools/versions.env")" "GO_VERSION=$V_APPLY" "versions.env updated"
# go-upgrade.yml uses dynamic expressions, so apply must leave it alone.
diff -u "$ROOT/.github/workflows/go-upgrade.yml" "$REPO_COPY/.github/workflows/go-upgrade.yml" >/dev/null ||
	{ echo "FAIL: go-upgrade.yml should not be modified by apply" >&2; exit 1; }
# check-versions.sh must catch library floor drift.
sed -i "s/^go ${kit_floor_before//./\\.}\$/go $MAJ.$((MIN + 1)).0/" "$REPO_COPY/drivers/redis/go.mod"
assert_fails "check-versions.sh must reject library module go directive drift" bash "$REPO_COPY/scripts/check-versions.sh"
echo "OK"

echo "== test 3: bench-compare (pass, noise p>=0.05, 8% ok, 15% fail, custom threshold, package named)"
HAVE_BENCHSTAT=1
if out="$(bash "$ROOT/scripts/install-tools.sh" benchstat 2>/dev/null)"; then
	eval "$(printf '%s\n' "$out" | grep -E '^BENCHSTAT_BIN=/')"
	export BENCHSTAT_BIN
elif [ "${CI:-}" = "true" ]; then
	echo "FAIL: benchstat could not be installed in CI" >&2
	exit 1
else
	HAVE_BENCHSTAT=0
	echo "SKIPPED: benchstat is not installed and could not be built (offline?); benchmark tests need it, CI runs them"
fi

if [ "$HAVE_BENCHSTAT" -eq 1 ]; then
	BDIR="$TMP/bench"
	mkdir -p "$BDIR"
	python3 - "$BDIR" <<'PY'
import os, sys
d = sys.argv[1]
def write(name, vals, pkg="example.com/probe"):
    with open(os.path.join(d, name), "w") as f:
        f.write(f"goos: linux\ngoarch: amd64\npkg: {pkg}\n")
        for v in vals:
            f.write(f"BenchmarkHot-4\t1000\t{v:.2f} ns/op\t16 B/op\t1 allocs/op\n")

write("base.txt", [100.0 + (i % 2) * 0.2 for i in range(10)])
write("ok8.txt", [108.0 + (i % 2) * 0.2 for i in range(10)])
write("slow15.txt", [115.0 + (i % 2) * 0.2 for i in range(10)])
# High variance, overlapping distributions: p >= 0.05 despite a >10% median difference.
write("noisy_base.txt", [100, 100, 100, 100, 100, 200, 200, 200, 200, 200])
write("noisy_new.txt", [90, 90, 90, 90, 150, 150, 210, 210, 210, 210])
PY
	bash "$ROOT/scripts/go-upgrade.sh" bench-compare "$BDIR/base.txt" "$BDIR/ok8.txt" >/dev/null
	bash "$ROOT/scripts/go-upgrade.sh" bench-compare "$BDIR/noisy_base.txt" "$BDIR/noisy_new.txt" >/dev/null
	assert_fails "15% slowdown with p<0.05 must fail" bash "$ROOT/scripts/go-upgrade.sh" bench-compare "$BDIR/base.txt" "$BDIR/slow15.txt"
	assert_fails "8% slowdown with --threshold 5 must fail" bash "$ROOT/scripts/go-upgrade.sh" bench-compare --threshold 5 "$BDIR/base.txt" "$BDIR/ok8.txt"
	out="$(bash "$ROOT/scripts/go-upgrade.sh" bench-compare "$BDIR/base.txt" "$BDIR/slow15.txt" 2>&1 || true)"
	assert_contains "$out" "example.com/probe.Hot-4" "regression names the package"
	echo "OK"
fi

echo "== test 4: run stops at the first failing stage and never skips one silently"
# A fake `go` stands in for the toolchains: it lists one benchmark in kit and
# prints a ns/op that depends on GOTOOLCHAIN, so no second toolchain is needed.
mkdir -p "$TMP/fakebin"
cat >"$TMP/fakebin/go" <<'FAKE'
#!/usr/bin/env bash
case "$*" in
*"-list ^Benchmark"*)
	if [ -z "${FAKE_NO_BENCH:-}" ] && [ "$(basename "$PWD")" = kit ]; then printf 'BenchmarkProbe\nok  \tprobe\t0.001s\n'; fi
	exit 0 ;;
*"-list ^TestFailClosed"*) exit 0 ;;
*"-bench="*)
	if [ -n "${FAKE_BENCH_FAIL:-}" ]; then echo "boom" >&2; exit 1; fi
	ns=100
	if [ "${GOTOOLCHAIN:-}" = "go${FAKE_SLOW_VERSION:-none}" ]; then ns="${FAKE_SLOW_NS:-130}"; fi
	printf 'goos: linux\ngoarch: amd64\npkg: probe\nBenchmarkProbe-4\t1000\t%d.%d ns/op\t16 B/op\t1 allocs/op\nPASS\n' "$ns" "$((RANDOM % 9))"
	exit 0 ;;
esac
echo "fake go: unexpected arguments: $*" >&2
exit 3
FAKE
chmod +x "$TMP/fakebin/go"

SCEN=0
new_scenario() { # new_scenario <gate-stub-body>: fresh repo copy with a stub gate.sh
	SCEN=$((SCEN + 1))
	REPO_RUN="$TMP/repo-run-$SCEN"
	OUT="$TMP/out-$SCEN"
	copy_repo "$REPO_RUN"
	rm -f "$REPO_RUN/scripts/fail-closed.sh" # tests supply their own stage 3
	printf '#!/usr/bin/env bash\n%s\n' "$1" >"$REPO_RUN/scripts/gate.sh"
	SCEN_ENV=("X_UNUSED=1")
}
# do_run <args...>: runs `go-upgrade.sh run` in the current scenario; sets RC.
do_run() {
	RC=0
	env GO_UPGRADE_GO="$TMP/fakebin/go" BENCHSTAT_BIN="${BENCHSTAT_BIN:-}" "${SCEN_ENV[@]}" \
		bash "$REPO_RUN/scripts/go-upgrade.sh" run --current "$CUR" --candidate "$V_APPLY" --out-dir "$OUT" "$@" >"$OUT.log" 2>&1 || RC=$?
}
expect_fail() { # expect_fail <stage>
	[ "$RC" -ne 0 ] || { echo "FAIL: run should have failed at $1" >&2; cat "$OUT.log" >&2; exit 1; }
	assert_eq "$(cat "$OUT/failed_stage.txt")" "$1" "failed stage"
	assert_contains "$(cat "$OUT/summary.md")" "FAILED" "summary records failure"
}
expect_pass() {
	[ "$RC" -eq 0 ] || { echo "FAIL: run should have passed" >&2; cat "$OUT.log" >&2; exit 1; }
	[ ! -e "$OUT/failed_stage.txt" ] || { echo "FAIL: failed_stage.txt exists on a pass" >&2; exit 1; }
	assert_contains "$(cat "$OUT/summary.md")" "PASSED" "summary records pass"
}
GATE_OK='echo "== versions"; echo "GATE PASSED"'
FC_OK='#!/usr/bin/env bash
echo "fail-closed: ok"'
SKIP_GATE='echo "== actionlint: skipped (actionlint not installed here; CI runs it)"; echo "GATE PASSED"'

# 4a. version drift stops at stage 1.
new_scenario "$GATE_OK"
sed -i "s/^GO_VERSION=.*/GO_VERSION=$V_APPLY/" "$REPO_RUN/tools/versions.env"
do_run
expect_fail check-versions
[ ! -e "$OUT/gate.log" ] || { echo "FAIL: gate ran after check-versions failed" >&2; exit 1; }

# 4b. a failing gate stops before fail-closed and benchmarks.
new_scenario 'echo "!! test FAILED"; echo "GATE FAILED: test"; exit 1'
do_run
expect_fail gate
[ ! -e "$OUT/fail-closed.log" ] || { echo "FAIL: fail-closed ran after the gate failed" >&2; exit 1; }

# 4c. a skipped gate stage is not a pass.
new_scenario "$SKIP_GATE"
do_run
expect_fail gate
assert_contains "$(cat "$OUT/summary.md")" "skipped stages (actionlint)" "summary names the skipped gate stage"

# 4d. fail-closed (#35) missing fails a real run; a failing script fails it too.
new_scenario "$GATE_OK"
do_run
expect_fail fail-closed
assert_contains "$(cat "$OUT/summary.md")" "Missing scripts/fail-closed.sh" "summary names the missing stage"
new_scenario "$GATE_OK"
printf '#!/usr/bin/env bash\necho "fail-closed: broken"\nexit 1\n' >"$REPO_RUN/scripts/fail-closed.sh"
do_run
expect_fail fail-closed
[ ! -e "$OUT/benchstat.txt" ] || { echo "FAIL: benchmarks ran after fail-closed failed" >&2; exit 1; }

# 4e. benchmarks (#39) missing fails a real run.
new_scenario "$GATE_OK"
printf '%s\n' "$FC_OK" >"$REPO_RUN/scripts/fail-closed.sh"
SCEN_ENV=(FAKE_NO_BENCH=1)
do_run
expect_fail benchmarks
assert_contains "$(cat "$OUT/summary.md")" "Missing Benchmark* suite" "summary names the missing benchmarks"

if [ "$HAVE_BENCHSTAT" -eq 1 ]; then
	# 4f. dry run: pending stages and skipped gate stages continue but are named.
	new_scenario "$SKIP_GATE"
	SCEN_ENV=(FAKE_NO_BENCH=1)
	do_run --allow-pending-stages
	expect_pass
	assert_contains "$(cat "$OUT/summary.md")" "PENDING (#35)" "dry run marks fail-closed pending"
	assert_contains "$(cat "$OUT/summary.md")" "PENDING (#39)" "dry run marks benchmarks pending"
	assert_contains "$(cat "$OUT/summary.md")" "skipped: actionlint" "dry run names the skipped gate stage"

	# 4g. a regression above the threshold fails at the benchmarks stage.
	new_scenario "$GATE_OK"
	printf '%s\n' "$FC_OK" >"$REPO_RUN/scripts/fail-closed.sh"
	SCEN_ENV=("FAKE_SLOW_VERSION=$V_APPLY" FAKE_SLOW_NS=130)
	do_run
	expect_fail benchmarks
	assert_contains "$(cat "$OUT/summary.md")" "REGRESSION DETECTED" "summary carries the benchstat verdict"
	assert_eq "$(grep -c '^BenchmarkProbe' "$OUT/go$CUR.txt")" "10" "old toolchain ran -count=10 interleaved"
	assert_eq "$(grep -c '^BenchmarkProbe' "$OUT/go$V_APPLY.txt")" "10" "candidate toolchain ran -count=10 interleaved"

	# 4h. a benchmark that cannot run fails the stage.
	new_scenario "$GATE_OK"
	printf '%s\n' "$FC_OK" >"$REPO_RUN/scripts/fail-closed.sh"
	SCEN_ENV=(FAKE_BENCH_FAIL=1)
	do_run
	expect_fail benchmarks

	# 4i. every stage green: pass, no failed_stage.txt, benchstat table in the summary.
	new_scenario "$GATE_OK"
	printf '%s\n' "$FC_OK" >"$REPO_RUN/scripts/fail-closed.sh"
	SCEN_ENV=("FAKE_SLOW_VERSION=$V_APPLY" FAKE_SLOW_NS=105)
	do_run
	expect_pass
	assert_contains "$(cat "$OUT/summary.md")" "benchstat" "summary carries the benchstat table"
fi
echo "OK"

echo "ALL go-upgrade TESTS PASSED"
