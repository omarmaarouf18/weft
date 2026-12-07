# Workflow

## Branches

| Branch | Who moves it | How |
|---|---|---|
| `dev` | owner | merges agent branches, then `make push` |
| `main` | owner | only `make release VERSION=vX.Y.Z` (fast-forward to a green `dev`, plus tags) |
| `agent/<TASK-ID>-<slug>` | one agent | commits in its own worktree; never pushed |

Pushes from linked worktrees and `agent/*` branches are refused twice: the worktree's
`remote.origin.pushurl` points nowhere, and `.githooks/pre-push` blocks them. A push that updates
`main` outside `make release` is refused by the hook.

## A task, start to finish

1. Owner: `make worktree-new TASK=WEFT-12 SLUG=bus-metrics` (creates `../weft-wt/WEFT-12`).
2. Agent, in that worktree:
   - read `AI_CONTEXT.md`, then the docs the change touches;
   - change code and tests;
   - `make check` → `make commit FILES="..." MSG="feat(WEFT-12): ..."` per logical change;
   - write `docs/worklog/WEFT-12.md` (template in `docs/worklog/README.md`): what changed, decisions,
     questions, literal gate output.
3. Owner: review, `git merge --no-ff agent/WEFT-12-bus-metrics` on `dev`, fold the worklog into
   `CHANGELOG.md` / `AI_CONTEXT.md`, `make check`, `make push`, `make worktree-remove TASK=WEFT-12`.

## The gate and stamps

`make check` runs `scripts/gate.sh`. On success it records a stamp for the exact tree it checked
(index + tracked changes + untracked files) under the common git dir. `make commit` and the
pre-commit hook refuse a commit whose tree has no stamp, so code that did not pass the gate cannot be
committed. There is no environment variable to bypass this, and `--no-verify` is forbidden.

## Module versions

The repository is one Go workspace of several modules, but only some of them are installable.

| Module | Tagged on release | Requires | Notes |
|---|---|---|---|
| `kit` | `kit/vX.Y.Z` | third-party modules only | the framework consumers import |
| `drivers/redis`, `drivers/mongo`, `drivers/otlp` | `drivers/<name>/vX.Y.Z` | `kit` at the lowest version it works with | one module per backend (ADR 0005) |
| `services`, `examples/orders`, `ports/saas-chat` | never | `kit` at the highest version a driver requires (`v0.0.0` before the first release), drivers at `v0.0.0`, plus `replace` | applications, built from this repository (Dockerfile, go.work); not installable and not versioned as modules. `make kit-version` raises their kit requirement so `go mod tidy` stays clean |
| `tools/weft` | not yet | nothing | #53 will tag it `tools/weft/vX.Y.Z` so `go install github.com/omarmaarouf18/weft/tools/weft@vX.Y.Z` works; it then must have no `replace` directive, because `go install pkg@version` refuses a module that has one |

Rules, enforced by `scripts/release.sh` and `scripts/kit-version.sh`:

1. **Tag names.** Go resolves a module in a subdirectory through the tag `<directory>/<version>`, so
   the kit is `kit/v1.2.3` and a driver is `drivers/redis/v1.2.3`. The repository tag `v1.2.3` has no
   module behind it: it drives the images and the GitHub release (the workflows trigger on `v*.*.*`,
   which does not match a tag containing a `/`).
2. **One version number per release.** Every library module is tagged with the release version, even
   a module whose code did not change, so users quote one number ("weft 1.4") and the shared
   conformance suites always match. The tags are pushed with `main` in one atomic push.
3. **No `/vN` suffix up to v1.** A v0 or v1 module path has no major suffix. From v2 on, the module
   path and every import must end in `/v2` (`.../kit/v2`). `release.sh` therefore refuses v2.0.0 and
   above until those paths exist: a breaking change after 1.0 is a new major, not a minor.
4. **A driver requires the lowest kit it works with, not the newest.** Go picks the highest version any
   module in a build requires, so the requirement in a driver's `go.mod` is a floor for the
   consumer's kit. If every driver release required the kit released with it, installing a driver
   patch would force a kit upgrade the driver does not need. So:
   - the first release sets each driver to the release version (`make kit-version VERSION=v1.0.0`:
     the placeholder `v0.0.0` has no tag and cannot be installed). The same command replaces a
     pre-release requirement when the release is stable, so `v1.0.0-rc.1` followed by `v1.0.0`
     works: the drivers move from the rc to `v1.0.0`;
   - a patch or minor release leaves the drivers alone, and `release.sh` only checks that each
     requirement is a real kit version: not a placeholder, not newer than the release, a tag that
     exists (or the release itself), and not a pre-release in a stable release;
   - a driver that starts using a kit API introduced in the next release raises its requirement in
     the same change (`make kit-version VERSION=<next version> DRIVERS=<name>`); requirements are
     never lowered. Before the first kit tag exists nothing can prove that a driver compiles against
     its floor (in the repository it builds against `../kit`), so reviewers check it. Once tags
     exist, the clean-room consumer test (#25) proves it: a fresh module that requires
     `kit@<floor>` and `drivers/<name>@<version>` and builds it.
5. **`replace` directives stay.** Drivers keep `replace .../kit => ../../kit` so a checkout builds
   against its own kit. Consumers ignore the replace directives of their dependencies, which is why
   point 4 matters.
6. **`go.work` and `go.work.sum`** exist for development and the gate only: they make the modules build
   together, and `go` commands in a consumer's module never read them. A release does not change them.
   Both are committed. `go.work.sum` collects checksums needed only in workspace mode and can gain lines
   when a Go command runs in the workspace; commit such a change only in the PR that needs it, and
   revert it when it appears as noise. The `go` and `toolchain` lines of `go.work` and every `go.mod`
   follow `tools/versions.env` (`scripts/check-versions.sh`).
7. **Pre-releases** (`v1.0.0-rc.1`) use the same scheme. They sort below the release, so once a
   stable tag exists a consumer asking for `@latest` gets the newest stable tag. While only
   pre-releases are tagged (the whole release-candidate phase), `@latest` is the newest
   pre-release, so candidate testing should name the tag explicitly.

`make release-dry-run` rehearses all of this in a throwaway clone with a local bare remote: the
refusals, `v1.0.0-rc.1` followed by `v1.0.0` (with `go mod tidy -diff` in every module and a
`GOWORK=off` build of `services` after each `kit-version`, as the gate would), a patch release
`v1.0.1` that leaves the drivers alone, and then a fresh module that `go get`s each tag through that
remote and builds it. It shows `drivers/redis@v1.0.1` pulling kit `v1.0.0`. The gate runs the same
rehearsal without the consumer step (`make release-dry-run NO_CONSUMER=1` does that by hand; the
consumer step needs the Go module proxy).

## Releases

1. Move the "Unreleased" notes in `CHANGELOG.md` under `## vX.Y.Z`. If this is the first release, or a
   driver now needs a kit API that is new in this release, run `make kit-version VERSION=vX.Y.Z`
   (add `DRIVERS="redis"` to raise a named driver); a plain patch release needs no driver change
   (see "Module versions"). Then `make check`, commit, `make push`.
2. Wait for CI on `dev`.
3. Rehearse with `make release-dry-run` whenever the release scripts or the module layout changed.
4. `make release VERSION=vX.Y.Z`. It checks: the version is valid and below v2, on `dev`, clean, equal
   to `origin/dev`, stamped, changelog section present, no tag of this version exists yet, every driver
   requires an existing kit version no newer than this release (`scripts/kit-version.sh --check`), and
   `main` fast-forwardable. It tags `vX.Y.Z`, `kit/vX.Y.Z` and `drivers/<name>/vX.Y.Z` and pushes
   `main` and all tags in one atomic push: a release is complete or absent.
5. GitHub builds the images (`images.yml`) and the release (`release.yml`) from the `vX.Y.Z` tag.

Projects then use `go get github.com/omarmaarouf18/weft/kit@vX.Y.Z` (plus the drivers they need) and the images
`ghcr.io/omarmaarouf18/weft-<service>:X.Y.Z`.

### Versions and compatibility

What a version number promises is set by the [compatibility policy](COMPATIBILITY.md).

- **Before v1.0.0:** a minor release may break an exported API; it needs a "Breaking" entry in the
  CHANGELOG.
- **From v1.0.0:** a minor release (`v1.N.0`) only adds and deprecates, a patch release (`v1.N.P`)
  only fixes, and nothing the policy covers is removed or changed incompatibly. A change that would
  break something is redesigned as an addition plus a `Deprecated:` notice, or waits for `v2.0.0`.
  There is no "breaking in a minor" any more. CHANGELOG sections are Added, Changed, Deprecated,
  Fixed and Security.
- **Backports:** `release/v1` is the maintenance branch for v1, created at the `v1.0.0` tag. A fix
  for a released version lands on `dev` first, is cherry-picked (`git cherry-pick -x`) onto
  `release/v1`, and the patch release `v1.N.(P+1)` is tagged from there; `main` does not move for
  it, and the next release from `dev` carries the same fix. Agents do not touch `release/v1`; like
  `main`, it moves only through the release script. The script supports only
  releases from `dev` today; extending it is tracked in #29.

## Reports

Every task report contains `git log --oneline dev..HEAD`, `git diff --stat dev..HEAD`, each
verification command with its literal output, and a list of anything not verified with the reason.
Never write output that was not captured.
