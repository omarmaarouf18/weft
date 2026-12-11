#!/usr/bin/env bash
#
# scripts/api-check.sh — fail on a breaking change to the exported Go API of
# the library modules (kit and drivers/*) compared with a base revision.
#
#   scripts/api-check.sh [--base <ref>] [--allow <file>]
#
#   --base   the revision to compare with. Default: the merge base of HEAD and
#            origin/dev (or dev). CI passes the pull request's base commit. A
#            release tag works too: `--base kit/v1.0.0` compares the tree with
#            what consumers have today.
#   --allow  file of intentionally allowed breaks (default
#            .github/api-breaks.allow; format and rules in docs/COMPATIBILITY.md,
#            section 7).
#
# The new side is the working tree, the old side is the base revision exported
# with `git archive`; neither is modified. For each library module (modules.sh
# --libs) `apidiff -m` writes the export data of both sides and compares them
# (apidiff is pinned in tools/versions.env; APIDIFF_BIN from the environment
# is used when it points at an executable). Only incompatible changes count;
# compatible ones (additions) are listed for the reviewer. Internal packages
# are not part of the API and are not compared.
#
# Fails closed: a module that cannot be loaded, a missing tool or an
# unreadable allow file is an error, never a pass. Exit 0 = no unallowed break,
# 1 = breaking change or error.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
# shellcheck source=../tools/versions.env
. tools/versions.env
export GOTOOLCHAIN="${GOTOOLCHAIN:-go$GO_VERSION}"

BASE=""
ALLOW=".github/api-breaks.allow"
while [ "$#" -gt 0 ]; do
	case "$1" in
	--base) BASE="${2:?--base needs a revision}"; shift 2 ;;
	--allow) ALLOW="${2:?--allow needs a file}"; shift 2 ;;
	*) echo "usage: scripts/api-check.sh [--base <ref>] [--allow <file>]" >&2; exit 2 ;;
	esac
done

if [ -z "$BASE" ]; then
	for ref in origin/dev dev; do
		if git rev-parse -q --verify "$ref^{commit}" >/dev/null; then BASE="$ref"; break; fi
	done
	[ -n "$BASE" ] || { echo "ERROR: no base to compare with (origin/dev not found); pass --base <ref>" >&2; exit 1; }
fi
git rev-parse -q --verify "$BASE^{commit}" >/dev/null ||
	{ echo "ERROR: base '$BASE' is not a commit here (CI: check out with fetch-depth: 0)" >&2; exit 1; }
BASE_SHA="$(git rev-parse "$BASE^{commit}")"
# Compare with the point the branch left the base at, so work that landed on
# the base since then does not read as removed here.
if MB="$(git merge-base HEAD "$BASE_SHA" 2>/dev/null)"; then BASE_SHA="$MB"; fi

if [ -z "${APIDIFF_BIN:-}" ] || [ ! -x "${APIDIFF_BIN:-}" ]; then
	out="$(bash scripts/install-tools.sh apidiff)" || { echo "ERROR: apidiff could not be installed" >&2; exit 1; }
	eval "$(printf '%s\n' "$out" | grep -E '^APIDIFF_BIN=/')"
fi

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
mkdir -p "$TMP/base"
git archive "$BASE_SHA" | tar -x -C "$TMP/base"

trim() { sed -E 's/^[[:space:]]+//; s/[[:space:]]+$//' <<<"$1"; }

# Allowed breaks: "<module> | <change> | <reason>"; blank lines and # comments
# are ignored. A line without a reason, or one that is not three fields, is an
# error: a break nobody explained is not allowed.
declare -A ALLOWED=() USED=()
if [ -e "$ALLOW" ]; then
	[ -f "$ALLOW" ] && [ -r "$ALLOW" ] || { echo "ERROR: $ALLOW is not a readable file" >&2; exit 1; }
	n=0
	while IFS= read -r line || [ -n "$line" ]; do
		n=$((n + 1))
		[[ "$line" =~ ^[[:space:]]*(#.*)?$ ]] && continue
		# Split on " | " (a change can contain a bare "|", for example in a
		# type constraint): module before the first, reason after the last.
		a_mod="" a_change="" a_reason=""
		if [[ "$line" == *" | "*" | "* ]]; then
			a_mod="$(trim "${line%% | *}")"
			a_reason="$(trim "${line##* | }")"
			a_change="${line#* | }"
			a_change="$(trim "${a_change% | *}")"
		fi
		if [ -z "$a_mod" ] || [ -z "$a_change" ] || [ -z "$a_reason" ]; then
			echo "ERROR: $ALLOW:$n: expected '<module> | <change> | <reason>' with all three fields" >&2
			exit 1
		fi
		ALLOWED["$a_mod|$a_change"]="$a_reason"
	done <"$ALLOW"
fi

module_path() { awk '/^module / {print $2; exit}' "$1/go.mod"; }

# export_data <dir> <module path> <out file>
export_data() {
	local dir="$1" path="$2" out="$3" err
	err="$(mktemp)"
	if ! (cd "$dir" && "$APIDIFF_BIN" -m -w "$out" "$path") >"$err" 2>&1; then
		echo "ERROR: apidiff could not load $path in $dir:" >&2
		sed 's/^/  /' "$err" >&2
		rm -f "$err"
		return 1
	fi
	rm -f "$err"
}

BLOCKED=()
ALLOWED_HITS=()
ERRORS=0

# Report one incompatible change: allowed with a reason, or blocking.
report() { # report <module> <change>
	local key="$1|$2"
	if [ -n "${ALLOWED[$key]+x}" ]; then
		USED["$key"]=1
		ALLOWED_HITS+=("$1: $2   [allowed: ${ALLOWED[$key]}]")
	else
		BLOCKED+=("$1: $2")
	fi
}

mapfile -t NEW_LIBS < <(bash scripts/modules.sh --libs)
if [ -f "$TMP/base/scripts/modules.sh" ]; then
	mapfile -t OLD_LIBS < <(cd "$TMP/base" && bash scripts/modules.sh --libs)
else
	OLD_LIBS=("${NEW_LIBS[@]}")
fi

for mod in "${OLD_LIBS[@]}"; do
	[ -f "$mod/go.mod" ] || report "$mod" "module removed"
done

for mod in "${NEW_LIBS[@]}"; do
	if [ ! -f "$TMP/base/$mod/go.mod" ]; then
		echo "== $mod: new module, nothing to compare"
		continue
	fi
	new_path="$(module_path "$mod")"
	old_path="$(module_path "$TMP/base/$mod")"
	echo "== $mod ($new_path) against $(git rev-parse --short "$BASE_SHA")"
	if [ "$new_path" != "$old_path" ]; then
		report "$mod" "module path changed from $old_path to $new_path"
	fi
	slug="${mod//\//_}"
	if ! export_data "$TMP/base/$mod" "$old_path" "$TMP/$slug.old" || ! export_data "$ROOT/$mod" "$new_path" "$TMP/$slug.new"; then
		ERRORS=$((ERRORS + 1))
		continue
	fi
	if ! "$APIDIFF_BIN" -m "$TMP/$slug.old" "$TMP/$slug.new" >"$TMP/$slug.diff" 2>"$TMP/$slug.err"; then
		echo "ERROR: apidiff could not compare $mod:" >&2
		sed 's/^/  /' "$TMP/$slug.err" >&2
		ERRORS=$((ERRORS + 1))
		continue
	fi
	# apidiff prints an "Incompatible changes:" and a "Compatible changes:"
	# section of "- <package>.<symbol>: <change>" lines.
	incompatible="$(awk '/^Incompatible changes:/ {s=1; next} /^[A-Za-z].*:$/ {s=0} s && /^- / {print substr($0, 3)}' "$TMP/$slug.diff")"
	compatible="$(awk '/^Compatible changes:/ {s=1; next} /^[A-Za-z].*:$/ {s=0} s && /^- / {print substr($0, 3)}' "$TMP/$slug.diff")"
	if [ -n "$compatible" ]; then
		echo "  additions (compatible):"
		printf '%s\n' "$compatible" | sed 's/^/    + /'
	fi
	while IFS= read -r change; do
		[ -n "$change" ] || continue
		report "$mod" "$change"
	done <<<"$incompatible"
done

for key in "${!ALLOWED[@]}"; do
	if [ -z "${USED[$key]+x}" ]; then
		echo "note: $ALLOW has an entry that no longer matches a break (remove it once the change is in the base): ${key/|/ | }"
	fi
done

if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
	{
		echo "### Go API compatibility against \`$(git rev-parse --short "$BASE_SHA")\`"
		[ "${#BLOCKED[@]}" -eq 0 ] || { echo "Breaking changes:"; printf -- '- `%s`\n' "${BLOCKED[@]}"; }
		[ "${#ALLOWED_HITS[@]}" -eq 0 ] || { echo "Allowed breaks (\`$ALLOW\`):"; printf -- '- `%s`\n' "${ALLOWED_HITS[@]}"; }
		if [ "${#BLOCKED[@]}" -eq 0 ] && [ "${#ALLOWED_HITS[@]}" -eq 0 ] && [ "$ERRORS" -eq 0 ]; then
			echo "No breaking changes."
		fi
	} >>"$GITHUB_STEP_SUMMARY"
fi

if [ "${#ALLOWED_HITS[@]}" -gt 0 ]; then
	echo "allowed breaking changes:"
	printf '  ~ %s\n' "${ALLOWED_HITS[@]}"
fi
FAILED=0
if [ "${#BLOCKED[@]}" -gt 0 ]; then
	FAILED=1
	echo "BLOCKED: breaking changes to the Go API of the library modules:"
	printf '  - %s\n' "${BLOCKED[@]}"
	cat <<EOF

The v1 compatibility policy (docs/COMPATIBILITY.md) does not allow these in
v1.x. Either keep the old API working (add instead of change, deprecate instead
of remove), or, if the owner has decided this break is intended, add one line
per change to $ALLOW:

  <module> | <change exactly as printed above> | <why, and who approved it>
EOF
fi
if [ "$ERRORS" -gt 0 ]; then
	FAILED=1
	echo "API CHECK ERROR: $ERRORS module(s) could not be compared; this is a failure, not a pass" >&2
fi
[ "$FAILED" -eq 0 ] || exit 1
echo "API CHECK PASSED: no unallowed breaking changes"
