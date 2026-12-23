#!/usr/bin/env bash
#
# scripts/check-maturity.sh [root] — every public package of kit and the
# drivers, and every ready service, has exactly one row in "Where each part
# stands" of docs/METHODOLOGY.md, with a known level, and a level above Tested
# names its evidence. A new package cannot ship without saying how far it has
# been proven, and a level cannot be raised by editing one word.
set -euo pipefail
ROOT="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
cd "$ROOT"
DOC=docs/METHODOLOGY.md

want="$({
	find kit drivers -name '*.go' ! -name '*_test.go' ! -path '*/internal/*' ! -path '*/testdata/*' -printf '%h\n'
	find services -mindepth 2 -maxdepth 2 -name main.go -printf '%h\n'
} | sort -u)"

rows="$(sed -n '/^## Where each part stands/,/^## /p' "$DOC" | grep '^| `' || true)"
[ -n "$rows" ] || { echo "BLOCKED: $DOC has no table under 'Where each part stands'"; exit 1; }
have="$(cut -d'|' -f2 <<<"$rows" | grep -o '`[^`]*`' | tr -d '`' | sort)"

fail=0
block() { echo "BLOCKED: $DOC: $*"; fail=1; }
for p in $(comm -23 <(echo "$want") <(sort -u <<<"$have")); do block "$p has no row"; done
for p in $(comm -13 <(echo "$want") <(sort -u <<<"$have")); do block "$p does not exist"; done
for p in $(uniq -d <<<"$have"); do block "$p has more than one row"; done
while IFS='|' read -r _ part _ level evidence _; do
	level="$(xargs <<<"$level")" evidence="$(xargs <<<"$evidence")"
	case "$level" in
	Tested) ;;
	Field-tested | Proven) [ -n "$evidence" ] || block "$(xargs <<<"$part") is $level but names no evidence" ;;
	*) block "$(xargs <<<"$part"): '$level' is not a level (Tested, Field-tested, Proven)" ;;
	esac
done <<<"$rows"

[ "$fail" -eq 0 ] && echo "maturity: OK ($(wc -l <<<"$want") parts)"
exit "$fail"
