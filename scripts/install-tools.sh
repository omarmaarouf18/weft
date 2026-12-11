#!/usr/bin/env bash
#
# scripts/install-tools.sh — install the pinned gate and upgrade tools
# (gosec, govulncheck, gitleaks, and optionally benchstat and apidiff). Used by
# scripts/gate.sh, scripts/go-upgrade.sh, and CI, so all scan/compare with
# the same versions. Versions come only from tools/versions.env.
#
# Usage: scripts/install-tools.sh [tool...]   (default: govulncheck gosec gitleaks; "all" adds benchstat and apidiff)
#
# Each tool is built once into ${XDG_CACHE_HOME:-~/.cache}/weft-tools/
# <name>-<version>/ and reused offline afterwards. A failed install is fatal:
# there is no fallback to @latest and no "skip the scan" path.
#
# stdout: KEY=<absolute path> per requested tool (GOSEC_BIN, GOVULNCHECK_BIN, GITLEAKS_BIN, BENCHSTAT_BIN, APIDIFF_BIN).
# stderr: progress.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=../tools/versions.env
. "$ROOT/tools/versions.env"
for var in GO_VERSION GOSEC_VERSION GOSEC_XTOOLS_VERSION GOVULNCHECK_VERSION GITLEAKS_VERSION BENCHSTAT_VERSION APIDIFF_VERSION; do
	[ -n "${!var:-}" ] || { echo "ERROR: $var is not set in tools/versions.env" >&2; exit 1; }
done

CACHE_ROOT="${XDG_CACHE_HOME:-$HOME/.cache}/weft-tools"
mkdir -p "$CACHE_ROOT"
WORK_DIR="$(mktemp -d)"
trap 'rm -rf "$WORK_DIR"' EXIT
export GOWORK=off

install_go_tool() { # install_go_tool <name> <cache dir> <go install args...>
	local name="$1" dir="$2" bin="$2/$1"
	shift 2
	if [ ! -x "$bin" ]; then
		echo "install-tools: building $name -> $bin" >&2
		(cd "$WORK_DIR" && GOBIN="$WORK_DIR/$name-bin" go install "$@") >&2 ||
			{ echo "ERROR: failed to install $name" >&2; exit 1; }
		mkdir -p "$dir"
		mv "$WORK_DIR/$name-bin/$name" "$bin"
	fi
	echo "$(echo "$name" | tr '[:lower:]' '[:upper:]')_BIN=$bin"
}

install_gosec() {
	local dir="$CACHE_ROOT/gosec-$GOSEC_VERSION-xtools-$GOSEC_XTOOLS_VERSION-go$GO_VERSION" bin
	bin="$dir/gosec"
	if [ ! -x "$bin" ]; then
		echo "install-tools: building gosec $GOSEC_VERSION (x/tools $GOSEC_XTOOLS_VERSION) -> $bin" >&2
		# gosec v2.29.0 pins an x/tools that cannot read Go 1.26 export data;
		# build it against GOSEC_XTOOLS_VERSION until a gosec release does.
		local mod="$WORK_DIR/gosec-build"
		mkdir -p "$mod"
		(cd "$mod" && go mod init gosec-build >/dev/null 2>&1 &&
			go get "github.com/securego/gosec/v2/cmd/gosec@$GOSEC_VERSION" "golang.org/x/tools@$GOSEC_XTOOLS_VERSION" &&
			go build -o "$mod/gosec" github.com/securego/gosec/v2/cmd/gosec) >&2 ||
			{ echo "ERROR: failed to build gosec" >&2; exit 1; }
		mkdir -p "$dir"
		mv "$mod/gosec" "$bin"
	fi
	echo "GOSEC_BIN=$bin"
}

if [ "$#" -eq 0 ]; then
	set -- govulncheck gosec gitleaks
elif [ "$#" -eq 1 ] && [ "$1" = "all" ]; then
	set -- govulncheck gosec gitleaks benchstat apidiff
fi

for tool in "$@"; do
	case "$tool" in
	govulncheck)
		install_go_tool govulncheck "$CACHE_ROOT/govulncheck-$GOVULNCHECK_VERSION-go$GO_VERSION" \
			"golang.org/x/vuln/cmd/govulncheck@$GOVULNCHECK_VERSION"
		;;
	gosec)
		install_gosec
		;;
	gitleaks)
		install_go_tool gitleaks "$CACHE_ROOT/gitleaks-$GITLEAKS_VERSION-go$GO_VERSION" \
			-ldflags "-X github.com/zricethezav/gitleaks/v8/version.Version=$GITLEAKS_VERSION" \
			"github.com/zricethezav/gitleaks/v8@$GITLEAKS_VERSION"
		;;
	benchstat)
		install_go_tool benchstat "$CACHE_ROOT/benchstat-$BENCHSTAT_VERSION-go$GO_VERSION" \
			"golang.org/x/perf/cmd/benchstat@$BENCHSTAT_VERSION"
		;;
	apidiff)
		install_go_tool apidiff "$CACHE_ROOT/apidiff-$APIDIFF_VERSION-go$GO_VERSION" \
			"golang.org/x/exp/cmd/apidiff@$APIDIFF_VERSION"
		;;
	*)
		echo "ERROR: unknown tool $tool (expected govulncheck, gosec, gitleaks, benchstat, apidiff, or all)" >&2
		exit 2
		;;
	esac
done
