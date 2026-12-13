#!/usr/bin/env bash
#
# scripts/release.sh <version> — cut a release (owner only).
#
# Preconditions: on dev, clean tree, dev equals origin/dev, the tree has a
# passing make check stamp, CHANGELOG.md has a "## <version>" section, and
# every driver requires a kit version that exists (scripts/kit-version.sh
# --check: placeholders, versions newer than the release and missing tags are
# refused; an older kit is fine, drivers require the lowest kit they work with).
# Then: fast-forward main to dev, tag <version> (the whole repository: images
# and the GitHub release) plus one Go module tag per tagged module
# (kit/<version>, drivers/<name>/<version>, tools/weft/<version> for
# `go install`; scripts/modules.sh --tagged), and push main and every tag in one
# atomic push, so a release is either complete or absent.
#
# Scheme and rationale: docs/WORKFLOW.md, "Module versions".
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
# shellcheck source=semver.sh
. scripts/semver.sh

v="${1:-}"
semver_parse "$v" || { echo "usage: make release VERSION=vX.Y.Z"; exit 1; }
# A Go module at major version 2 or higher needs /vN in its import path; the
# modules here do not have it, so tagging v2.0.0 would produce modules that
# cannot be fetched. Add the suffixes (docs/WORKFLOW.md) before lifting this.
[ "$SV_MAJOR" -le 1 ] || { echo "BLOCKED: $v needs /v$SV_MAJOR module paths (see docs/WORKFLOW.md, Module versions)"; exit 1; }
[ "$(git rev-parse --abbrev-ref HEAD)" = "dev" ] || { echo "BLOCKED: release from dev"; exit 1; }
[ -z "$(git status --porcelain)" ] || { echo "BLOCKED: working tree is not clean"; exit 1; }
git fetch -q --tags origin
[ "$(git rev-parse HEAD)" = "$(git rev-parse origin/dev)" ] || { echo "BLOCKED: dev differs from origin/dev (make push first)"; exit 1; }
bash scripts/gate-stamp.sh covers "$(git rev-parse HEAD^{tree})" || { echo "BLOCKED: run make check on this commit first"; exit 1; }
grep -q "^## $v\b" CHANGELOG.md || { echo "BLOCKED: CHANGELOG.md has no '## $v' section"; exit 1; }
git rev-parse -q --verify "refs/tags/$v" >/dev/null && { echo "BLOCKED: tag $v exists"; exit 1; }
mapfile -t libs < <(bash scripts/modules.sh --tagged)
for lib in "${libs[@]}"; do
	git rev-parse -q --verify "refs/tags/$lib/$v" >/dev/null && { echo "BLOCKED: tag $lib/$v exists"; exit 1; }
done
bash scripts/kit-version.sh --check "$v" || { echo "BLOCKED: fix the driver requirements above (make kit-version VERSION=$v, make check, commit)"; exit 1; }
if git rev-parse -q --verify origin/main >/dev/null; then
	git merge-base --is-ancestor origin/main HEAD || { echo "BLOCKED: main is not an ancestor of dev (cannot fast-forward)"; exit 1; }
fi

git tag -a "$v" -m "weft $v"
refs=("refs/tags/$v")
for lib in "${libs[@]}"; do
	git tag -a "$lib/$v" -m "$lib $v"
	refs+=("refs/tags/$lib/$v")
done
CORE_RELEASE=1 git push --atomic origin "HEAD:refs/heads/main" "${refs[@]}"
echo "RELEASED $v: main -> $(git rev-parse --short HEAD)"
for lib in "${libs[@]}"; do
	case "$lib" in
	tools/*) echo "  go install github.com/omarmaarouf18/weft/$lib@$v" ;;
	*) echo "  go get github.com/omarmaarouf18/weft/$lib@$v" ;;
	esac
done
