#!/usr/bin/env bash
#
# scripts/go-upgrade.sh — automated Go toolchain discovery, application, and
# regression/security gating for weft.
#
# Subcommands:
#   select [--version X.Y.Z]
#       Find the newest stable Go release >= MIN_RELEASE_AGE_DAYS old (or
#       validate a forced version) and print key=value results.
#   plan [--forced X.Y.Z] [--go-fix X.Y.Z] [--dep-fixes N] [--routine true|false]
#       Decide what the workflow should do, from the facts it has gathered, and
#       print key=value results (should_run, current, candidate, reason, mode).
#       mode is `security` when scripts/vuln-fix.sh found a reachable
#       vulnerability that has a fix (--go-fix: the Go release that fixes it,
#       --dep-fixes: how many third-party findings have a fixed version), else
#       `routine`, else `none`. A security fix goes to the fixed Go release at once
#       (no MIN_RELEASE_AGE_DAYS wait: a patch release for an advisory is the
#       reason to move) and never beyond it; a dependency-only fix keeps the
#       current toolchain (candidate == current). Routine mode is the
#       MIN_RELEASE_AGE_DAYS discovery, taken only with --routine true.
#   apply <version>
#       Update GO_VERSION, toolchain lines (go.work + all go.mod), hardcoded
#       workflow go-version lines, and Dockerfile FROM golang:<version>.
#       Never modifies the `go` directive of library modules (kit, drivers/*).
#   bench-compare [--threshold PCT] [--alpha P] <old.txt> <new.txt>
#       Compare benchmark results with benchstat; fail if any benchmark is
#       statistically slower (p < alpha) by more than threshold %.
#   run --current X.Y.Z --candidate X.Y.Z [--out-dir DIR] [--allow-pending-stages] [--security-fix]
#       Run the upgrade gate in order and stop at the first failure:
#         1. check-versions.sh
#         2. gate.sh (full gate under candidate toolchain; a skipped gate
#            stage fails the upgrade unless --allow-pending-stages)
#         3. fail-closed tests (#35)
#         4. interleaved benchmarks (#39, -count=10, benchstat)
#       --allow-pending-stages (dry runs only) lets a missing #35/#39 stage or a
#       skipped gate stage continue; the summary marks each as PENDING/skipped.
#
# Network failures while discovering a release are errors (exit 1), never
# "no upgrade needed".
#
# Test seams (used by scripts/go-upgrade_test.sh, not set in CI):
#   GO_DL_JSON_FILE, GO_RELEASE_DATES_FILE, GO_UPGRADE_NOW_EPOCH,
#   GO_SKIP_DOWNLOAD_CHECK, GO_UPGRADE_GO (the go binary used by `run`).
set -euo pipefail

# Tunable policy thresholds (one documented place; override via env if needed).
MIN_RELEASE_AGE_DAYS="${MIN_RELEASE_AGE_DAYS:-14}"
BENCH_COUNT="${BENCH_COUNT:-10}"
BENCH_ALPHA="${BENCH_ALPHA:-0.05}"
BENCH_MAX_SLOWDOWN_PCT="${BENCH_MAX_SLOWDOWN_PCT:-10}"
GO_BIN="${GO_UPGRADE_GO:-go}"

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

die() { echo "go-upgrade: ERROR: $*" >&2; exit 1; }

valid_semver() { [[ "${1#go}" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; }

current_go_version() {
	# shellcheck source=../tools/versions.env
	. "$ROOT/tools/versions.env"
	[ -n "${GO_VERSION:-}" ] || die "GO_VERSION is empty in tools/versions.env"
	printf '%s\n' "$GO_VERSION"
}

cmd_select() {
	local forced="" cur=""
	while [ "$#" -gt 0 ]; do
		case "$1" in
		--version) forced="${2:-}"; shift 2 ;;
		*) die "select: unknown argument $1" ;;
		esac
	done
	cur="$(current_go_version)"
	forced="${forced#go}"

	python3 - "$cur" "$forced" "$MIN_RELEASE_AGE_DAYS" <<'PY'
import datetime
import email.utils
import json
import os
import re
import sys
import urllib.error
import urllib.request

cur_str, forced, min_age_s = sys.argv[1], sys.argv[2], sys.argv[3]
min_age = int(min_age_s)
ver_re = re.compile(r"([0-9]+)\.([0-9]+)\.([0-9]+)", re.ASCII)

def ver_tuple(s):
    m = ver_re.fullmatch(s)
    if not m:
        raise ValueError(f"invalid Go version {s!r} (expected X.Y.Z)")
    return tuple(int(x) for x in m.groups())

cur_t = ver_tuple(cur_str)

def release_timestamp(ver):
    """Epoch seconds of the source archive, or None when it is missing or has
    no Last-Modified header (callers skip such a release, never accept it).
    Network and server errors propagate: they must fail the run."""
    dates_file = os.environ.get("GO_RELEASE_DATES_FILE", "")
    if dates_file:
        with open(dates_file, "r", encoding="utf-8") as f:
            data = json.load(f)
        if ver not in data:
            return None
        return email.utils.parsedate_to_datetime(data[ver]).timestamp()
    url = f"https://dl.google.com/go/go{ver}.src.tar.gz"
    req = urllib.request.Request(url, method="HEAD")
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:
            lm = resp.headers.get("Last-Modified")
            if not lm:
                return None
            return email.utils.parsedate_to_datetime(lm).timestamp()
    except urllib.error.HTTPError as e:
        if e.code == 404:
            return None
        raise

def fail(msg):
    print(f"go-upgrade: ERROR: {msg}", file=sys.stderr)
    sys.exit(1)

def out(should_run, candidate, reason):
    print(f"should_run={'true' if should_run else 'false'}")
    print(f"current={cur_str}")
    print(f"candidate={candidate}")
    print(f"reason={reason}")

if forced:
    try:
        cand_t = ver_tuple(forced)
    except ValueError as e:
        print(f"go-upgrade: ERROR: {e}", file=sys.stderr)
        sys.exit(1)
    if cand_t == cur_t:
        out(False, "", f"already on {cur_str}")
        sys.exit(0)
    if cand_t < cur_t:
        print(f"go-upgrade: ERROR: forced version {forced} is older than current {cur_str}", file=sys.stderr)
        sys.exit(1)
    if os.environ.get("GO_SKIP_DOWNLOAD_CHECK", "") != "1":
        try:
            ts = release_timestamp(forced)
        except Exception as e:
            fail(f"could not check go{forced} on dl.google.com: {e}")
        if ts is None:
            fail(f"release go{forced} not found on dl.google.com (or it has no Last-Modified header)")
    out(True, forced, f"forced candidate {forced}")
    sys.exit(0)

dl_file = os.environ.get("GO_DL_JSON_FILE", "")
if dl_file:
    with open(dl_file, "r", encoding="utf-8") as f:
        releases = json.load(f)
else:
    with urllib.request.urlopen("https://go.dev/dl/?mode=json&include=all", timeout=30) as resp:
        releases = json.load(resp)

candidates = []
for item in releases:
    if not item.get("stable"):
        continue
    v = item.get("version", "")
    if not v.startswith("go"):
        continue
    v = v[2:]
    if not ver_re.match(v):
        continue
    if ver_tuple(v) > cur_t:
        candidates.append(v)

candidates.sort(key=ver_tuple, reverse=True)
now_env = os.environ.get("GO_UPGRADE_NOW_EPOCH", "")
now_ts = float(now_env) if now_env else datetime.datetime.now(datetime.timezone.utc).timestamp()

for cand in candidates:
    try:
        ts = release_timestamp(cand)
    except Exception as e:
        # A network or server error is not "no upgrade needed": fail the run.
        fail(f"could not check release date of go{cand}: {e}")
    if ts is None:
        continue
    age_days = (now_ts - ts) / 86400.0
    if age_days >= min_age:
        out(True, cand, f"stable release {cand} is {age_days:.1f}d old (>= {min_age}d)")
        sys.exit(0)

out(False, "", f"no stable release >= {min_age}d old newer than {cur_str}")
PY
}

cmd_plan() {
	local forced="" go_fix="" dep_fixes=0 routine=false cur sel
	while [ "$#" -gt 0 ]; do
		case "$1" in
		--forced) forced="${2:-}"; shift 2 ;;
		--go-fix) go_fix="${2:-}"; shift 2 ;;
		--dep-fixes) dep_fixes="${2:-0}"; shift 2 ;;
		--routine) routine="${2:-false}"; shift 2 ;;
		*) die "plan: unknown argument $1" ;;
		esac
	done
	[[ "$dep_fixes" =~ ^[0-9]+$ ]] || die "plan: --dep-fixes must be a number, got '$dep_fixes'"
	[ -z "$go_fix" ] || valid_semver "$go_fix" || die "plan: invalid --go-fix '$go_fix'"
	cur="$(current_go_version)"
	local mode=routine
	if [ -n "$go_fix" ] || [ "$dep_fixes" -gt 0 ]; then mode=security; fi

	if [ -n "$forced" ]; then
		sel="$(cmd_select --version "$forced")"
	elif [ -n "$go_fix" ]; then
		sel="$(cmd_select --version "$go_fix")"
		sel="$(printf '%s\n' "$sel" | sed "s/^reason=.*/reason=security fix: go$go_fix fixes a reachable vulnerability/")"
	elif [ "$dep_fixes" -gt 0 ]; then
		sel="$(printf 'should_run=true\ncurrent=%s\ncandidate=%s\nreason=security fix: %s reachable dependency vulnerabilit%s with a fixed version\n' \
			"$cur" "$cur" "$dep_fixes" "$([ "$dep_fixes" -eq 1 ] && echo y || echo ies)")"
	elif [ "$routine" = "true" ]; then
		sel="$(cmd_select)"
	else
		sel="$(printf 'should_run=false\ncurrent=%s\ncandidate=\nreason=no reachable vulnerability has a fix, and this is not a routine toolchain check\n' "$cur")"
		mode=none
	fi
	printf '%s\n' "$sel"
	echo "mode=$mode"
}

cmd_apply() {
	local ver="${1:-}"
	ver="${ver#go}"
	valid_semver "$ver" || die "apply: expected X.Y.Z, got '${ver:-}'"

	cd "$ROOT"
	# 1. tools/versions.env
	python3 - "$ROOT/tools/versions.env" "$ver" <<'PY'
import re, sys
path, ver = sys.argv[1], sys.argv[2]
with open(path, "r", encoding="utf-8") as f:
    src = f.read()
out, n = re.subn(r"(?m)^GO_VERSION=.*$", f"GO_VERSION={ver}", src)
if n != 1:
    raise SystemExit(f"expected 1 GO_VERSION line in {path}, got {n}")
with open(path, "w", encoding="utf-8") as f:
    f.write(out)
PY

	# 2. go.work and every module's go.mod: toolchain line only (never raise library `go` directives).
	GOTOOLCHAIN=local go work edit -toolchain="go$ver"
	local mod
	for mod in $(bash "$ROOT/scripts/modules.sh"); do
		(cd "$ROOT/$mod" && GOWORK=off GOTOOLCHAIN=local go mod edit -toolchain="go$ver")
	done

	# 3. Hardcoded go-version lines in workflows (dynamic ${{ ... }} expressions stay untouched).
	python3 - "$ROOT/.github/workflows" "$ver" <<'PY'
import glob, os, re, sys
wf_dir, ver = sys.argv[1], sys.argv[2]
pat = re.compile(r"(go-version:[ \t]*['\"]?)(\d+\.\d+\.\d+)(['\"]?)")
for path in sorted(glob.glob(os.path.join(wf_dir, "*.yml"))):
    with open(path, "r", encoding="utf-8") as f:
        src = f.read()
    out = pat.sub(lambda m: f"{m.group(1)}{ver}{m.group(3)}", src)
    if out != src:
        with open(path, "w", encoding="utf-8") as f:
            f.write(out)
PY

	# 4. Dockerfile build image
	python3 - "$ROOT/Dockerfile" "$ver" <<'PY'
import re, sys
path, ver = sys.argv[1], sys.argv[2]
with open(path, "r", encoding="utf-8") as f:
    src = f.read()
out, n = re.subn(r"(?m)^(FROM[ \t]+golang:)(\d+\.\d+\.\d+)([ \t]+|$)", rf"\g<1>{ver}\3", src)
if n < 1:
    raise SystemExit(f"no FROM golang:<version> line found in {path}")
with open(path, "w", encoding="utf-8") as f:
    f.write(out)
PY

	echo "applied Go toolchain go$ver"
}

ensure_benchstat() {
	if [ -n "${BENCHSTAT_BIN:-}" ] && [ -x "${BENCHSTAT_BIN:-}" ]; then
		return 0
	fi
	local out
	out="$(bash "$ROOT/scripts/install-tools.sh" benchstat)" || die "failed to install benchstat"
	eval "$(printf '%s\n' "$out" | grep -E '^BENCHSTAT_BIN=/')"
	export BENCHSTAT_BIN
}

cmd_bench_compare() {
	local threshold="$BENCH_MAX_SLOWDOWN_PCT" alpha="$BENCH_ALPHA"
	while [ "$#" -gt 0 ]; do
		case "$1" in
		--threshold) threshold="${2:-}"; shift 2 ;;
		--alpha) alpha="${2:-}"; shift 2 ;;
		--) shift; break ;;
		-*) die "bench-compare: unknown flag $1" ;;
		*) break ;;
		esac
	done
	[ "$#" -eq 2 ] || die "usage: go-upgrade.sh bench-compare [--threshold PCT] [--alpha P] <old.txt> <new.txt>"
	local old="$1" new="$2"
	[ -s "$old" ] || die "bench-compare: empty or missing baseline file $old"
	[ -s "$new" ] || die "bench-compare: empty or missing candidate file $new"

	ensure_benchstat
	local table csv
	table="$("$BENCHSTAT_BIN" -alpha "$alpha" "$old" "$new")"
	csv="$("$BENCHSTAT_BIN" -alpha "$alpha" -format csv "$old" "$new" 2>/dev/null)"
	printf '%s\n' "$table"

	python3 - "$csv" "$threshold" "$alpha" <<'PY'
import csv
import io
import re
import sys

raw_csv, threshold_s, alpha_s = sys.argv[1], sys.argv[2], sys.argv[3]
threshold = float(threshold_s)
alpha = float(alpha_s)

# Units where +pct means slower, vs rate units where -pct means slower.
TIME_UNITS = {"sec/op", "ns/op", "us/op", "µs/op", "ms/op", "s/op"}
RATE_UNITS = {"B/s", "KB/s", "MB/s", "GB/s", "ops/s"}

unit = None
pkg = ""
rows_seen = 0
regressions = []

reader = csv.reader(io.StringIO(raw_csv))
for row in reader:
    if not row:
        unit = None
        continue
    if len(row) == 1:
        if row[0].startswith("pkg: "):
            pkg = row[0][len("pkg: "):].strip()
        continue
    if row[0] == "" and len(row) >= 7 and row[5] == "vs base":
        unit = row[1]
        continue
    if unit is None or row[0] == "geomean" or (row[0] == "" and len(row) >= 2):
        continue
    if len(row) < 7:
        continue
    name, vs_base, p_col = row[0], row[5].strip(), row[6].strip()
    if pkg:
        name = f"{pkg}.{name}"
    rows_seen += 1
    pm = re.search(r"p=([0-9.]+)", p_col)
    if not pm:
        continue
    p_val = float(pm.group(1))
    if p_val >= alpha:
        continue
    dm = re.match(r"^([+-])([0-9.]+)%$", vs_base)
    if not dm:
        continue
    sign, pct = dm.group(1), float(dm.group(2))
    if unit in TIME_UNITS and sign == "+" and pct > threshold:
        regressions.append(f"{name} ({unit}): +{pct:.2f}% slower (p={p_val:.3f} < {alpha}, limit +{threshold:.1f}%)")
    elif unit in RATE_UNITS and sign == "-" and pct > threshold:
        regressions.append(f"{name} ({unit}): -{pct:.2f}% slower (p={p_val:.3f} < {alpha}, limit -{threshold:.1f}%)")

if rows_seen == 0:
    print("bench-compare: ERROR: benchstat produced zero benchmark rows", file=sys.stderr)
    sys.exit(1)

if regressions:
    print("")
    print("REGRESSION DETECTED:")
    for r in regressions:
        print(f"  - {r}")
    sys.exit(1)

print("")
print(f"bench-compare: OK ({rows_seen} metric rows checked, limit >{threshold:.1f}% slower at p<{alpha})")
PY
}

discover_benchmarks() {
	local tc="$1" mod
	for mod in $(bash "$ROOT/scripts/modules.sh"); do
		(cd "$ROOT/$mod" && GOTOOLCHAIN="$tc" "$GO_BIN" test -list '^Benchmark' ./... 2>/dev/null) |
			awk -v mod="$mod" '/^Benchmark/ {print mod; exit}'
	done
}

discover_fail_closed_tests() {
	local tc="$1" mod
	for mod in $(bash "$ROOT/scripts/modules.sh"); do
		(cd "$ROOT/$mod" && GOTOOLCHAIN="$tc" "$GO_BIN" test -list '^TestFailClosed' ./... 2>/dev/null) |
			awk -v mod="$mod" '/^TestFailClosed/ {print mod; exit}'
	done
}

cmd_run() {
	local cur="" cand="" out_dir="" allow_pending=0 security_fix=0
	while [ "$#" -gt 0 ]; do
		case "$1" in
		--current) cur="${2:-}"; shift 2 ;;
		--candidate) cand="${2:-}"; shift 2 ;;
		--out-dir) out_dir="${2:-}"; shift 2 ;;
		--allow-pending-stages) allow_pending=1; shift ;;
		--security-fix) security_fix=1; shift ;;
		*) die "run: unknown argument $1" ;;
		esac
	done
	cur="${cur#go}"
	cand="${cand#go}"
	[ -n "$cur" ] || cur="$(current_go_version)"
	valid_semver "$cur" || die "run: invalid --current '$cur'"
	valid_semver "$cand" || die "run: invalid --candidate '$cand'"
	if [ -z "$out_dir" ]; then
		out_dir="$(mktemp -d)"
	else
		mkdir -p "$out_dir"
	fi

	cd "$ROOT"
	local -a stage_lines=()
	local failed_stage=""
	local bench_table=""

	record_stage() { stage_lines+=("| $1 | $2 | $3 |"); }

	# Stage 1: check-versions.sh
	echo "=== Stage 1: check-versions ==="
	if bash "$ROOT/scripts/check-versions.sh" >"$out_dir/versions.log" 2>&1; then
		cat "$out_dir/versions.log"
		record_stage "check-versions" "PASS" "Consistent across tools/versions.env, go.work, go.mod, workflows, Dockerfile"
	else
		cat "$out_dir/versions.log"
		record_stage "check-versions" "FAIL" "Version drift detected (see versions.log)"
		failed_stage="check-versions"
	fi

	# Stage 2: full gate (gate.sh) under candidate toolchain
	if [ -z "$failed_stage" ]; then
		echo "=== Stage 2: gate (GOTOOLCHAIN=go$cand) ==="
		if (
			unset GOSEC_BIN GOVULNCHECK_BIN GITLEAKS_BIN
			export GOTOOLCHAIN="go$cand"
			export CI="${CI:-true}"
			bash "$ROOT/scripts/gate.sh"
		) >"$out_dir/gate.log" 2>&1; then
			tail -n 30 "$out_dir/gate.log"
			# gate.sh prints "== <stage>: skipped (...)" when an optional tool is
			# missing. A skipped stage is not a pass: fail unless this is a dry run.
			local skipped
			skipped="$(grep -E '^== .*: skipped \(' "$out_dir/gate.log" | sed -e 's/^== //' -e 's/: skipped.*//' | paste -sd, - || true)"
			if [ -z "$skipped" ]; then
				record_stage "gate" "PASS" "versions, gofmt, tidy, build-vet, test (-race), weft-smoke, gosec, govulncheck, gitleaks, actionlint, compose, go-upgrade-tests"
			elif [ "$allow_pending" -eq 1 ]; then
				echo "WARNING: gate stages skipped ($skipped); dry-run continuing (non-dry-run refuses)" >&2
				record_stage "gate" "PASS (skipped: $skipped)" "scripts/gate.sh passed under go$cand, but these stages were skipped; allowed only in dry_run=true"
			else
				echo "ERROR: gate stages skipped ($skipped); refusing upgrade" >&2
				record_stage "gate" "FAIL" "scripts/gate.sh skipped stages ($skipped) under go$cand; a skipped stage is not a pass"
				failed_stage="gate"
			fi
		else
			tail -n 60 "$out_dir/gate.log"
			record_stage "gate" "FAIL" "scripts/gate.sh failed under go$cand (see gate.log)"
			failed_stage="gate"
		fi
	fi

	# Stage 3: fail-closed tests (#35)
	if [ -z "$failed_stage" ]; then
		echo "=== Stage 3: fail-closed (#35) ==="
		if [ -f "$ROOT/scripts/fail-closed.sh" ]; then
			if GOTOOLCHAIN="go$cand" bash "$ROOT/scripts/fail-closed.sh" >"$out_dir/fail-closed.log" 2>&1; then
				cat "$out_dir/fail-closed.log"
				record_stage "fail-closed" "PASS" "scripts/fail-closed.sh passed under go$cand"
			else
				cat "$out_dir/fail-closed.log"
				record_stage "fail-closed" "FAIL" "scripts/fail-closed.sh failed under go$cand"
				failed_stage="fail-closed"
			fi
		else
			local fc_mods
			fc_mods="$(discover_fail_closed_tests "go$cand" || true)"
			if [ -n "$fc_mods" ]; then
				local fc_ok=1 m
				: >"$out_dir/fail-closed.log"
				for m in $fc_mods; do
					if ! (cd "$ROOT/$m" && GOTOOLCHAIN="go$cand" "$GO_BIN" test -race -count=1 -run '^TestFailClosed' ./...) >>"$out_dir/fail-closed.log" 2>&1; then
						fc_ok=0
					fi
				done
				cat "$out_dir/fail-closed.log"
				if [ "$fc_ok" -eq 1 ]; then
					record_stage "fail-closed" "PASS" "TestFailClosed suite passed under go$cand"
				else
					record_stage "fail-closed" "FAIL" "TestFailClosed suite failed under go$cand"
					failed_stage="fail-closed"
				fi
			elif [ "$allow_pending" -eq 1 ]; then
				echo "WARNING: fail-closed stage (#35) is not present yet; dry-run continuing (non-dry-run refuses)" >&2
				record_stage "fail-closed" "PENDING (#35)" "No scripts/fail-closed.sh or TestFailClosed suite yet; allowed only in dry_run=true"
			elif [ "$security_fix" -eq 1 ]; then
				echo "WARNING: fail-closed stage (#35) is not present yet; allowed for a security fix" >&2
				record_stage "fail-closed" "NOT PRESENT (#35)" "No scripts/fail-closed.sh or TestFailClosed suite yet; allowed because this change fixes a reachable vulnerability"
			else
				echo "ERROR: fail-closed stage (#35) not found; refusing upgrade" >&2
				record_stage "fail-closed" "FAIL" "Missing scripts/fail-closed.sh or TestFailClosed suite (#35)"
				failed_stage="fail-closed"
			fi
		fi
	fi

	# Stage 4: interleaved benchmarks (#39) + benchstat regression gate
	if [ -z "$failed_stage" ]; then
		echo "=== Stage 4: benchmarks (#39, interleaved -count=$BENCH_COUNT) ==="
		local bench_mods
		bench_mods="$(discover_benchmarks "go$cand" || true)"
		if [ "$cand" = "$cur" ]; then
			echo "stage 4 skipped: the toolchain does not change ($cur)"
			record_stage "benchmarks" "N/A" "Toolchain unchanged ($cur); there is nothing to compare"
		elif [ -z "$bench_mods" ]; then
			if [ "$allow_pending" -eq 1 ]; then
				echo "WARNING: no Benchmark* tests found (#39); dry-run continuing (non-dry-run refuses)" >&2
				record_stage "benchmarks" "PENDING (#39)" "No benchmarks present yet; allowed only in dry_run=true"
			elif [ "$security_fix" -eq 1 ]; then
				echo "WARNING: no Benchmark* tests found (#39); allowed for a security fix" >&2
				record_stage "benchmarks" "NOT PRESENT (#39)" "No benchmarks present yet; allowed because this change fixes a reachable vulnerability"
			else
				echo "ERROR: no Benchmark* tests found (#39); refusing upgrade" >&2
				record_stage "benchmarks" "FAIL" "Missing Benchmark* suite (#39)"
				failed_stage="benchmarks"
			fi
		else
			ensure_benchstat
			local old_file="$out_dir/go${cur}.txt"
			local new_file="$out_dir/go${cand}.txt"
			: >"$old_file"
			: >"$new_file"
			local round mod bench_ok=1 first second
			# bench_once <toolchain> <module> <outfile>: one -count=1 run.
			bench_once() {
				(cd "$ROOT/$2" && GOTOOLCHAIN="$1" "$GO_BIN" test -run='^$' -bench=. -benchmem -count=1 ./...) >>"$3" 2>"$out_dir/bench.err" ||
					{ cat "$out_dir/bench.err" >&2; return 1; }
			}
			for round in $(seq 1 "$BENCH_COUNT"); do
				for mod in $bench_mods; do
					# Alternate which toolchain goes first so neither always runs
					# on a cold or warm machine.
					if [ $((round % 2)) -eq 1 ]; then
						first="cur"; second="cand"
					else
						first="cand"; second="cur"
					fi
					local pair
					for pair in "$first" "$second"; do
						if [ "$pair" = "cur" ]; then
							bench_once "go$cur" "$mod" "$old_file" || { bench_ok=0; break 3; }
						else
							bench_once "go$cand" "$mod" "$new_file" || { bench_ok=0; break 3; }
						fi
					done
				done
			done
			if [ "$bench_ok" -eq 0 ]; then
				record_stage "benchmarks" "FAIL" "Benchmark execution failed (see bench.err)"
				failed_stage="benchmarks"
			else
				if (cd "$out_dir" && "$ROOT/scripts/go-upgrade.sh" bench-compare --threshold "$BENCH_MAX_SLOWDOWN_PCT" --alpha "$BENCH_ALPHA" "go${cur}.txt" "go${cand}.txt") >"$out_dir/benchstat.txt" 2>&1; then
					cat "$out_dir/benchstat.txt"
					bench_table="$(cat "$out_dir/benchstat.txt")"
					record_stage "benchmarks" "PASS" "No benchmark slower by >${BENCH_MAX_SLOWDOWN_PCT}% at p<${BENCH_ALPHA} (n=${BENCH_COUNT} interleaved)"
				else
					cat "$out_dir/benchstat.txt"
					bench_table="$(cat "$out_dir/benchstat.txt")"
					record_stage "benchmarks" "FAIL" "Regression exceeding >${BENCH_MAX_SLOWDOWN_PCT}% at p<${BENCH_ALPHA}"
					failed_stage="benchmarks"
				fi
			fi
		fi
	fi

	# Write summary.md and failed_stage.txt
	{
		if [ "$cand" = "$cur" ]; then
			echo "## Dependency fix check (Go \`$cur\` unchanged)"
		else
			echo "## Go toolchain upgrade check: \`$cur\` -> \`$cand\`"
		fi
		echo ""
		if [ -n "$failed_stage" ]; then
			echo "**Result: FAILED** at stage \`$failed_stage\` (staying on \`$cur\` as control)."
		else
			echo "**Result: PASSED**"
		fi
		echo ""
		echo "| Stage | Status | Details |"
		echo "|---|---|---|"
		printf '%s\n' "${stage_lines[@]}"
		if [ -n "$bench_table" ]; then
			echo ""
			echo "### Benchmark comparison (\`benchstat\`)"
			echo ""
			echo '```text'
			printf '%s\n' "$bench_table"
			echo '```'
		fi
	} >"$out_dir/summary.md"

	if [ -n "$failed_stage" ]; then
		printf '%s\n' "$failed_stage" >"$out_dir/failed_stage.txt"
		return 1
	fi
	rm -f "$out_dir/failed_stage.txt"
	return 0
}

case "${1:-}" in
select) shift; cmd_select "$@" ;;
plan) shift; cmd_plan "$@" ;;
apply) shift; cmd_apply "$@" ;;
bench-compare) shift; cmd_bench_compare "$@" ;;
run) shift; cmd_run "$@" ;;
*)
	echo "usage: scripts/go-upgrade.sh {select|plan|apply|bench-compare|run} ..." >&2
	exit 2
	;;
esac
