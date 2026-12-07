#!/usr/bin/env bash
#
# scripts/semver.sh — semantic-version helpers, sourced by release.sh and
# kit-version.sh (not executable on its own).
#
#   semver_valid <vX.Y.Z[-pre]>   exit 0 if it is a release or pre-release tag
#   semver_parse <v>              sets SV_MAJOR SV_MINOR SV_PATCH SV_PRE
#   semver_cmp <a> <b>            prints -1, 0 or 1 (semver 2.0 precedence)
#   semver_is_placeholder <v>     exit 0 for the "not yet released" kit
#                                 requirement of in-repo modules: v0.0.0 or
#                                 the zero pseudo-version `go mod tidy` writes
#
# Tags are v-prefixed, without build metadata (Go modules ignore it).

SEMVER_RE='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-([0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*))?$'

semver_parse() {
	[[ "${1:-}" =~ $SEMVER_RE ]] || return 1
	SV_MAJOR="${BASH_REMATCH[1]}"
	SV_MINOR="${BASH_REMATCH[2]}"
	SV_PATCH="${BASH_REMATCH[3]}"
	SV_PRE="${BASH_REMATCH[5]}"
}

semver_valid() { semver_parse "${1:-}"; }

semver_is_placeholder() {
	[[ "${1:-}" == "v0.0.0" || "${1:-}" == "v0.0.0-00010101000000-000000000000" ]]
}

# _semver_cmp_pre <a> <b>: compare two pre-release strings ("" = a release).
_semver_cmp_pre() {
	local a="$1" b="$2" i x y
	[ "$a" = "$b" ] && { echo 0; return; }
	[ -z "$a" ] && { echo 1; return; } # a release outranks any pre-release
	[ -z "$b" ] && { echo -1; return; }
	local -a pa pb
	IFS=. read -r -a pa <<<"$a"
	IFS=. read -r -a pb <<<"$b"
	for ((i = 0; i < ${#pa[@]} && i < ${#pb[@]}; i++)); do
		x="${pa[i]}" y="${pb[i]}"
		[ "$x" = "$y" ] && continue
		if [[ "$x" =~ ^[0-9]+$ && "$y" =~ ^[0-9]+$ ]]; then
			((10#$x < 10#$y)) && { echo -1; return; } || { echo 1; return; }
		fi
		[[ "$x" =~ ^[0-9]+$ ]] && { echo -1; return; } # numeric < alphanumeric
		[[ "$y" =~ ^[0-9]+$ ]] && { echo 1; return; }
		[[ "$x" < "$y" ]] && { echo -1; return; } || { echo 1; return; }
	done
	((${#pa[@]} < ${#pb[@]})) && { echo -1; return; }
	((${#pa[@]} > ${#pb[@]})) && { echo 1; return; }
	echo 0
}

semver_cmp() {
	local -a a b
	local i
	semver_parse "$1" || { echo "semver_cmp: invalid version '$1'" >&2; return 2; }
	a=("$SV_MAJOR" "$SV_MINOR" "$SV_PATCH")
	local a_pre="$SV_PRE"
	semver_parse "$2" || { echo "semver_cmp: invalid version '$2'" >&2; return 2; }
	b=("$SV_MAJOR" "$SV_MINOR" "$SV_PATCH")
	for i in 0 1 2; do
		((10#${a[i]} < 10#${b[i]})) && { echo -1; return; }
		((10#${a[i]} > 10#${b[i]})) && { echo 1; return; }
	done
	_semver_cmp_pre "$a_pre" "$SV_PRE"
}
