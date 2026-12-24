#!/usr/bin/env bash
#
# scripts/check-upgrade-patch.sh <patch> — allow only what a Go upgrade changes.
#
# The patch comes from the go-upgrade job that also ran the tests of every
# dependency; the job that applies it holds a token able to push workflow
# files. So before anything is applied or run from it, every changed line must
# be one that scripts/go-upgrade.sh apply or scripts/vuln-fix.sh apply-deps
# writes:
#   tools/versions.env       the GO_VERSION line
#   .github/workflows/*.yml  go-version lines
#   Dockerfile               the FROM golang:<version> line
#   go.work                  go and toolchain lines
#   go.mod                   go, toolchain and require lines (never replace)
#   go.sum, go.work.sum      checksum lines
# New, deleted, renamed, binary and mode-changed files are refused.
# Run it from the commit the patch is for, before `git apply`.
set -euo pipefail

[ -f "${1:-}" ] || { echo "usage: scripts/check-upgrade-patch.sh <patch>" >&2; exit 2; }

python3 -I - "$1" <<'PY'
import re, sys

VERSION = r"\d+\.\d+(?:\.\d+)?"
MODULE = r"[A-Za-z0-9._~/-]+"
SEMVER = r"v[0-9][0-9A-Za-z.+-]*"
GO_LINES = rf"go {VERSION}|toolchain go{VERSION}|"
RULES = [  # (file, the whole of a changed line)
    (r"tools/versions\.env", rf"GO_VERSION={VERSION}"),
    (r"\.github/workflows/[A-Za-z0-9_-]+\.yml", rf"[ \t]*(?:- )?go-version:[ \t]*(['\"]?){VERSION}\1"),
    (r"Dockerfile", rf"FROM golang:{VERSION}(?: AS [a-z]+)?"),
    (r"go\.work", GO_LINES),
    (r"(?:[A-Za-z0-9_-]+/)*go\.mod",
     GO_LINES + rf"|require \(|\)|(?:require |\t){MODULE} {SEMVER}(?: // indirect)?"),
    (r"(?:(?:[A-Za-z0-9_-]+/)*go\.sum|go\.work\.sum)", rf"{MODULE} {SEMVER}(?:/go\.mod)? h1:[A-Za-z0-9+/]{{43}}="),
]
HUNK = re.compile(r"@@ -\d+(?:,(\d+))? \+\d+(?:,(\d+))? @@")


def refuse(n, why, line):
    sys.exit(f"BLOCKED: upgrade patch line {n}: {why}: {line[:160]!r}")


with open(sys.argv[1], encoding="utf-8", errors="strict", newline="\n") as f:
    lines = f.read().split("\n")
if lines and lines[-1] == "":
    lines.pop()

files, changed, rule, path = 0, 0, None, None
stage = "start"  # start -> diff -> old -> new -> hunks
old = new = 0  # lines the current hunk still has
for n, line in enumerate(lines, 1):
    if old > 0 or new > 0:
        kind, text = line[:1], line[1:]
        if kind == " ":
            old, new = old - 1, new - 1
        elif kind in ("+", "-"):
            old, new = (old, new - 1) if kind == "+" else (old - 1, new)
            changed += 1
            if not re.fullmatch(rule, text):
                refuse(n, f"not a line an upgrade writes in {path}", line)
        else:
            refuse(n, "malformed hunk", line)
        if old < 0 or new < 0:
            refuse(n, "malformed hunk", line)
        continue
    if line.startswith("diff --git "):
        m = re.fullmatch(r"diff --git a/(\S+) b/(\S+)", line)
        if not m or m[1] != m[2] or stage not in ("start", "hunks"):
            refuse(n, "unexpected file header", line)
        path = m[1]
        rule = next((r for p, r in RULES if re.fullmatch(p, path)), None)
        if rule is None:
            refuse(n, "an upgrade does not change this file", line)
        files, stage = files + 1, "diff"
    elif stage == "diff" and re.fullmatch(r"index [0-9a-f]+\.\.[0-9a-f]+ 100644", line):
        pass
    elif stage == "diff" and line == f"--- a/{path}":
        stage = "old"
    elif stage == "old" and line == f"+++ b/{path}":
        stage = "new"
    elif stage in ("new", "hunks") and (m := HUNK.match(line)):
        old, new = (int(x) if x is not None else 1 for x in m.groups())
        stage = "hunks"
    else:
        refuse(n, "only edits of existing files are allowed", line)
if old or new or stage != "hunks" or not changed:
    sys.exit("BLOCKED: upgrade patch is empty or cut short")
print(f"upgrade patch: OK ({files} file(s), {changed} changed line(s))")
PY
