#!/usr/bin/env bash
#
# scripts/kit-version.sh — manage the kit version each driver module requires.
#
#   kit-version.sh <version> [driver ...]   set requirements (owner; then make
#                                           check and commit)
#   kit-version.sh --check <version>        verify them for a release of
#                                           <version> (release.sh runs this)
#
# Why: inside the repository every driver builds against ../kit (go.work and a
# replace directive), but `go get` ignores replace directives. A driver tagged
# drivers/<name>/vX.Y.Z therefore has to require a kit version that exists as a
# kit/vA.B.C tag, or it cannot be installed.
#
# Policy (docs/WORKFLOW.md, "Module versions"): a driver requires the LOWEST
# kit it works with, not the newest, so installing a driver never forces a kit
# upgrade the driver does not need. So the set mode:
#   - sets every driver that still has the placeholder requirement (v0.0.0 or
#     the zero pseudo-version) to <version>: the first release;
#   - raises the named drivers to <version>: do this when a driver starts using
#     a kit API that is new in <version>;
#   - replaces a pre-release requirement (v1.0.0-rc.1) when <version> is stable;
#   - leaves every other driver alone, even on a newer release.
# It never lowers a requirement. Applications (services, examples, ports) are
# not tagged and keep their replace directives, but their kit requirement is
# raised to the highest one a driver has, so `go mod tidy` stays clean.
#
# The check fails when a driver's requirement is a placeholder, is not a valid
# version, is newer than the release, is a pre-release while the release is
# not, or names a kit/vA.B.C tag that does not exist (the release itself is
# allowed: its tag is created next).
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=semver.sh
. "$ROOT/scripts/semver.sh"
KIT_PATH="github.com/omarmaarouf18/weft/kit"
USAGE="usage: make kit-version VERSION=vX.Y.Z [DRIVERS='redis mongo']   |   scripts/kit-version.sh --check vX.Y.Z"

command -v jq >/dev/null || { echo "ERROR: jq is required"; exit 1; }

mode=set
if [ "${1:-}" = "--check" ]; then mode=check; shift; fi
v="${1:-}"
semver_valid "$v" || { echo "$USAGE"; exit 1; }
shift || true

# kit_req <module dir>: the kit version the module requires (empty if none).
kit_req() {
	(cd "$ROOT/$1" && GOWORK=off go mod edit -json) |
		jq -r --arg p "$KIT_PATH" '[.Require[]? | select(.Path == $p) | .Version][0] // empty'
}

mapfile -t DRIVERS < <(bash "$ROOT/scripts/modules.sh" --libs | grep '^drivers/' || true)

if [ "$mode" = check ]; then
	rc=0
	for mod in "${DRIVERS[@]}"; do
		req="$(kit_req "$mod")"
		why=""
		if [ -z "$req" ]; then why="does not require kit"
		elif semver_is_placeholder "$req"; then why="requires the placeholder kit $req (run: make kit-version VERSION=$v)"
		elif ! semver_valid "$req"; then why="requires kit $req, which is not a version tag"
		elif [ "$(semver_cmp "$req" "$v")" -gt 0 ]; then why="requires kit $req, newer than the release $v"
		elif semver_parse "$req" && [ -n "$SV_PRE" ] && semver_parse "$v" && [ -z "$SV_PRE" ]; then why="requires the pre-release kit $req but $v is a stable release"
		elif [ "$req" != "$v" ] && ! git -C "$ROOT" rev-parse -q --verify "refs/tags/kit/$req" >/dev/null; then why="requires kit $req, but the tag kit/$req does not exist"
		fi
		if [ -n "$why" ]; then echo "BLOCKED: $mod $why"; rc=1; else echo "$mod: requires kit $req (ok)"; fi
	done
	exit "$rc"
fi

# Set mode. Resolve the named drivers ("redis" or "drivers/redis").
declare -A named=()
for d in "$@"; do
	d="${d#drivers/}"
	[ -d "$ROOT/drivers/$d" ] || { echo "ERROR: no driver module drivers/$d"; exit 1; }
	named["drivers/$d"]=1
done
for mod in "${DRIVERS[@]}"; do
	req="$(kit_req "$mod")"
	if [ -n "$req" ] && ! semver_is_placeholder "$req" && semver_valid "$req" && [ "$(semver_cmp "$req" "$v")" -gt 0 ]; then
		echo "ERROR: $mod already requires kit $req, newer than $v (requirements are never lowered)"
		exit 1
	fi
done
# A requirement that cannot be released with a stable <version> is replaced like
# a placeholder: a pre-release (v1.0.0-rc.1 before v1.0.0).
needs_set() { # needs_set <req>
	[ -z "$1" ] || semver_is_placeholder "$1" && return 0
	semver_parse "$1" && [ -n "$SV_PRE" ] && semver_parse "$v" && [ -z "$SV_PRE" ]
}
for mod in "${DRIVERS[@]}"; do
	req="$(kit_req "$mod")"
	if needs_set "$req" || [ -n "${named[$mod]:-}" ]; then
		if [ "$req" = "$v" ]; then echo "$mod: already requires kit $v"; continue; fi
		(cd "$ROOT/$mod" && GOWORK=off go mod edit -require="$KIT_PATH@$v")
		echo "$mod: requires kit $v (was ${req:-none})"
	else
		echo "$mod: kept at kit $req (lowest policy)"
	fi
done

# The applications (services, examples, ports) build against ../kit but their
# go.mod must still satisfy the drivers' requirements, or `go mod tidy` rewrites
# it and the gate fails: raise their kit requirement to the highest one a
# driver now has. They are never tagged and keep their replace directives.
top=""
for mod in "${DRIVERS[@]}"; do
	req="$(kit_req "$mod")"
	if [ -n "$req" ] && ! semver_is_placeholder "$req" && { [ -z "$top" ] || [ "$(semver_cmp "$req" "$top")" -gt 0 ]; }; then top="$req"; fi
done
if [ -n "$top" ]; then
	mapfile -t libs < <(bash "$ROOT/scripts/modules.sh" --libs)
	for mod in $(bash "$ROOT/scripts/modules.sh"); do
		printf '%s\n' "${libs[@]}" | grep -qx "$mod" && continue
		req="$(kit_req "$mod")"
		[ -n "$req" ] || continue
		if semver_is_placeholder "$req" || [ "$(semver_cmp "$req" "$top")" -lt 0 ]; then
			(cd "$ROOT/$mod" && GOWORK=off go mod edit -require="$KIT_PATH@$top")
			echo "$mod: requires kit $top (was $req)"
		fi
	done
fi
