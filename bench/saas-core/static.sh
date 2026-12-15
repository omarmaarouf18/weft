#!/usr/bin/env bash
# Static numbers that need no running stack: production and test lines of Go, binary size and
# number of packages linked, per service. Same method for both sides, so the figures compare.
#
#   SAAS_CORE=~/Projects/saas-core/core bash bench/saas-core/static.sh [outfile.md]
#
# Lines are counted with `wc -l` over *.go, excluding *_test.go, *.pb.go and testdata: blank lines
# and comments included on both sides. Binaries are built the way each Dockerfile builds them
# (CGO_ENABLED=0, -ldflags="-s -w"; weft adds -trimpath). GOTAGS=nogrpc builds the weft side the way
# its image is built (without gRPC).
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WEFT="$(cd "$HERE/../.." && pwd)"
SAAS_CORE="${SAAS_CORE:-$HOME/Projects/saas-core/core}"
OUT="${1:-/dev/stdout}"
[ -d "$SAAS_CORE/services" ] || { echo "static.sh: saas-core not found at $SAAS_CORE (set SAAS_CORE)" >&2; exit 1; }
TMP="$(mktemp -d)"; trap 'rm -rf "$TMP"' EXIT

loc() { # loc <dir> prod|test
  if [ "$2" = prod ]; then
    find "$1" -name '*.go' ! -name '*_test.go' ! -name '*.pb.go' ! -path '*/testdata/*' -print0
  else
    find "$1" -name '*_test.go' ! -path '*/testdata/*' -print0
  fi | xargs -0 cat 2>/dev/null | wc -l
}
size() { stat -c %s "$1" 2>/dev/null || stat -f %z "$1"; }
mib() { awk -v b="$1" 'BEGIN { printf "%.1f", b / 1048576 }'; }

# name | saas-core dir | main package | weft dir | weft main package ("-" when not rewritten yet)
ROWS='
chat|services/chat-service|./cmd|ports/saas-chat|.
gateway|services/api-gateway|./cmd|services/gateway|.
auth|services/auth-service|./cmd|services/auth|.
notification|services/notification-service|./cmd|ports/saas-notification|.
user|services/user-service|./cmd|-|-
'

{
echo "| service | original prod LOC | original test LOC | original binary | original packages | weft prod LOC | weft test LOC | weft binary | weft packages |"
echo "|---|---:|---:|---:|---:|---:|---:|---:|---:|"
while IFS='|' read -r name od opkg wd wpkg; do
  [ -n "$name" ] || continue
  op=$(loc "$SAAS_CORE/$od" prod); ot=$(loc "$SAAS_CORE/$od" test)
  (cd "$SAAS_CORE/$od" && CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o "$TMP/old-$name" "$opkg") >/dev/null 2>&1 || true
  ob="n/a"; [ -f "$TMP/old-$name" ] && ob="$(mib "$(size "$TMP/old-$name")") MiB"
  od_pk=$(cd "$SAAS_CORE/$od" && go list -deps "$opkg" 2>/dev/null | wc -l | tr -d ' ')
  if [ "$wd" = "-" ]; then
    wp="-"; wt="-"; wb="-"; wk="-"
  else
    wp=$(loc "$WEFT/$wd" prod); wt=$(loc "$WEFT/$wd" test)
    (cd "$WEFT/$wd" && CGO_ENABLED=0 go build -trimpath -tags "${GOTAGS:-}" -ldflags="-s -w" -o "$TMP/new-$name" "$wpkg") >/dev/null 2>&1 || true
    wb="n/a"; [ -f "$TMP/new-$name" ] && wb="$(mib "$(size "$TMP/new-$name")") MiB"
    wk=$(cd "$WEFT/$wd" && go list -deps "$wpkg" 2>/dev/null | wc -l | tr -d ' ')
  fi
  echo "| $name | $op | $ot | $ob | $od_pk | $wp | $wt | $wb | $wk |"
done <<< "$ROWS"
echo
echo "saas-core shared/infra (compile-time library, prod LOC): $(loc "$SAAS_CORE/shared/infra" prod)"
echo "weft kit (prod LOC):                                      $(loc "$WEFT/kit" prod)"
echo
echo "go: $(go version)  saas-core: $(git -C "$SAAS_CORE" rev-parse --short HEAD 2>/dev/null || echo '?')  weft: $(git -C "$WEFT" rev-parse --short HEAD)"
echo "note: the weft gateway, auth and notification rows are the ready services, which are not feature-equivalent to the originals (see the plan); only chat is a like-for-like port today."
} > "$OUT"
