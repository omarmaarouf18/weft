#!/usr/bin/env bash
# scripts/modules.sh — print the Go modules of the workspace (from go.work),
# one directory per line, without the leading "./".
#
#   scripts/modules.sh          every module in go.work
#   scripts/modules.sh --libs   the library modules, which are what consumers
#                               `go get` and what releases tag: kit first,
#                               then drivers/<name>. Applications (services,
#                               examples, ports) are never tagged as modules.
#   scripts/modules.sh --tagged what a release tags as a Go module: the
#                               library modules, then tools/weft, the CLI that
#                               `go install .../tools/weft@vX.Y.Z` installs.
#                               It requires nothing from the repository, so it
#                               is not a library: api-check and kit-version
#                               leave it alone.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
all() { sed -n '/^use (/,/^)/p' "$ROOT/go.work" | grep -E '^\s+\./' | sed -E 's#^\s+\./##'; }
case "${1:-}" in
"") all ;;
--libs) { echo kit; all | grep '^drivers/' || true; } ;;
--tagged) { echo kit; all | grep '^drivers/' || true; all | grep -x 'tools/weft' || true; } ;;
*) echo "usage: scripts/modules.sh [--libs|--tagged]" >&2; exit 2 ;;
esac
