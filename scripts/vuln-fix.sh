#!/usr/bin/env bash
#
# scripts/vuln-fix.sh — find reachable vulnerabilities that have a published fix
# and apply the dependency part of that fix. Used by .github/workflows/go-upgrade.yml
# to keep `govulncheck` green without a human; also runnable by hand.
#
#   GOVULNCHECK_BIN=<path> scripts/vuln-fix.sh scan <findings.tsv>
#       Runs govulncheck in every module of the workspace and writes one line per
#       reachable finding to <findings.tsv>:  module-dir  OSV-id  vulnerable-module  fixed-version
#       (the standard library is the module "stdlib"; its fixed version is a Go
#       release). Prints key=value lines (for $GITHUB_OUTPUT):
#         go_fix=X.Y.Z       highest Go release that fixes a reachable stdlib finding, or empty
#         dep_fixes=N        reachable third-party findings with a fixed version
#         unfixed=ID,ID      reachable findings with no fixed version yet (nothing to apply)
#         osv_ids=ID,ID      every reachable finding
#       "Reachable" is the same test as scripts/govulncheck-module.sh uses, so a
#       clean scan means the gate's govulncheck stage passes. A govulncheck failure
#       (database unreachable, load error) fails the scan: it never reads as clean.
#
#   scripts/vuln-fix.sh apply-deps <findings.tsv>
#       `go get module@fixed` in the module that reported each third-party
#       finding, then tidies those modules and syncs the workspace. It raises the
#       dependency to exactly the fixed version and nothing else, so the diff is
#       the smallest change that clears the finding. The Go toolchain is not
#       touched here: scripts/go-upgrade.sh apply does that.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PREFIX="github.com/omarmaarouf18/weft/"

die() { echo "vuln-fix: ERROR: $*" >&2; exit 1; }

# go_ver_gt A B: A and B are X.Y.Z; true when A > B.
go_ver_gt() { [ "$(printf '%s\n%s\n' "$1" "$2" | sort -V | tail -n 1)" = "$1" ] && [ "$1" != "$2" ]; }

cmd_scan() {
	local out="${1:-}"
	[ -n "$out" ] || die "usage: GOVULNCHECK_BIN=<path> scripts/vuln-fix.sh scan <findings.tsv>"
	: "${GOVULNCHECK_BIN:?GOVULNCHECK_BIN must be set}"
	cd "$ROOT"
	: >"$out"
	local err json rc m
	err="$(mktemp)"
	trap 'rm -f "$err"' RETURN
	for m in $(bash scripts/modules.sh); do
		rc=0
		json="$(cd "$m" && "$GOVULNCHECK_BIN" -format json ./... 2>"$err")" || rc=$?
		if { [ "$rc" -ne 0 ] && [ "$rc" -ne 3 ]; } ||
			! printf '%s\n' "$json" | jq -e -s 'any(.[]; type == "object" and .config != null)' >/dev/null 2>&1; then
			echo "vuln-fix: govulncheck failed on $m (exit $rc):" >&2
			sed 's/^/  /' "$err" >&2
			exit 1
		fi
		printf '%s\n' "$json" | jq -r --arg p "$PREFIX" --arg m "$m" \
			'select(.finding != null and (.finding.trace | any(.package != null and (.package | startswith($p)))))
			 | [$m, .finding.osv, .finding.trace[0].module, (.finding.fixed_version // "")] | @tsv' >>"$out"
	done
	sort -u -o "$out" "$out"

	local go_fix="" dep_fixes=0 unfixed="" ids="" dir osv mod fixed v
	while IFS=$'\t' read -r dir osv mod fixed; do
		[ -n "$osv" ] || continue
		case ",$ids," in *",$osv,"*) ;; *) ids="${ids:+$ids,}$osv" ;; esac
		if [ -z "$fixed" ]; then
			case ",$unfixed," in *",$osv,"*) ;; *) unfixed="${unfixed:+$unfixed,}$osv" ;; esac
			continue
		fi
		if [ "$mod" = "stdlib" ]; then
			v="${fixed#go}"
			[[ "$v" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "unexpected stdlib fixed version '$fixed' for $osv"
			if [ -z "$go_fix" ] || go_ver_gt "$v" "$go_fix"; then go_fix="$v"; fi
		else
			dep_fixes=$((dep_fixes + 1))
		fi
	done <"$out"
	echo "go_fix=$go_fix"
	echo "dep_fixes=$dep_fixes"
	echo "unfixed=$unfixed"
	echo "osv_ids=$ids"
}

cmd_apply_deps() {
	local in="${1:-}"
	[ -f "$in" ] || die "usage: scripts/vuln-fix.sh apply-deps <findings.tsv>"
	cd "$ROOT"
	export GOWORK=off
	local dir osv mod fixed touched=" "
	while IFS=$'\t' read -r dir osv mod fixed; do
		[ -n "$osv" ] || continue
		[ "$mod" != "stdlib" ] || continue
		[ -n "$fixed" ] || continue
		echo "== $dir: $mod@$fixed ($osv)"
		(cd "$dir" && go get "$mod@$fixed")
		case "$touched" in *" $dir "*) ;; *) touched="$touched$dir " ;; esac
	done <"$in"
	for dir in $touched; do
		echo "== tidy $dir"
		(cd "$dir" && go mod tidy)
	done
	unset GOWORK
	if [ "$touched" != " " ]; then
		go work sync
	fi
}

case "${1:-}" in
scan) shift; cmd_scan "$@" ;;
apply-deps) shift; cmd_apply_deps "$@" ;;
*)
	echo "usage: scripts/vuln-fix.sh {scan|apply-deps} <findings.tsv>" >&2
	exit 2
	;;
esac
