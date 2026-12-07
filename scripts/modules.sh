#!/usr/bin/env bash
# scripts/modules.sh — print the Go modules of the workspace (from go.work),
# one directory per line, without the leading "./".
#
#   scripts/modules.sh          every module in go.work
#   scripts/modules.sh --libs   the library modules, which are what consumers
#                               `go get` and what releases tag: kit first,
#                               then drivers/<name>. Applications (services,
#                               examples, ports) and tools are never tagged
#                               as modules.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
all() { sed -n '/^use (/,/^)/p' "$ROOT/go.work" | grep -E '^\s+\./' | sed -E 's#^\s+\./##'; }
case "${1:-}" in
"") all ;;
--libs) { echo kit; all | grep '^drivers/' || true; } ;;
*) echo "usage: scripts/modules.sh [--libs]" >&2; exit 2 ;;
esac
