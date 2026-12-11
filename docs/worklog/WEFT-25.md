# WEFT-25: clean-room consumer test

## Changed
- `scripts/consumer-test.sh`: new. Tag mode (`<version>`) and ref mode (`--ref <commit>`). Builds
  each library module alone in a fresh module (proves each driver against its own kit floor) and a
  minimal service (`service.Main`, redis + mongo + otlp drivers) that is built, vetted, tested with
  `-race` and run (`-check-env`, `/healthz`, a route, `-healthcheck`).
- `.github/workflows/consumer-test.yml`: new. Nightly (dev as a ref, newest tag in tag mode),
  pull requests that touch the script or a `go.mod`, manual (version or ref).
- `.github/workflows/release-stable.yml`: runs the script before `release.sh` (ref mode, the commit
  being released: a failure creates no tag) and after it (tag mode through the public proxy: a
  failure stops before the GitHub release and the images).
- `Makefile`: `make consumer-test VERSION=... | REF=...`.
- `docs/WORKFLOW.md`, `docs/CI_CD_AND_HOOKS.md`: the new "Consumer test" section and workflow row.

## Findings from the first clean install (dev at c01e05a)
- `go get kit@<commit>` in a fresh module works. `go get drivers/redis@<commit>` does not: every
  driver requires `kit v0.0.0`, which has no tag, and `go` reports
  `requires kit@v0.0.0, not kit@<commit>`. A driver cannot be installed from this repository until
  the first release runs `make kit-version VERSION=vX.Y.Z` (docs/WORKFLOW.md rule 4). This is the
  documented placeholder, not a new bug; nothing in the tree was changed for it.
- Ref mode therefore maps a non-tag kit requirement to the kit at the same commit (a consumer-side
  `replace`) and prints a NOTE. With that, kit, redis, mongo and otlp build alone and the service
  builds, vets, passes `-race` tests and runs.

## Decisions
- `scripts/release.sh` is not changed: `make release-dry-run` runs it against a local bare remote
  that the module proxy cannot see. The release workflow runs the test around it instead, which is
  what blocks a release (before the tags exist, and again on the published tags).
- No tag trigger: a release pushes five tags and GitHub sends no push events for that. Release
  candidates are checked by running the workflow with the rc version (the process itself is #30).
- Not done: generating a service with `weft new` in the fresh module. `tools/weft` is not
  installable outside the repository yet (#53); add that step to the script once it is.

## Verification (literal output)
See the PR description.

## Not verified
- Tag mode against the real public proxy: no kit/driver tag exists yet. It was run against a
  local bare remote with tags `v1.0.0` (passes) and `v1.0.1` (a driver requiring a nonexistent
  kit: fails, exit 1).
