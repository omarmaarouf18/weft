# Workflow

The mechanics of building and releasing. The whole process these steps belong to, with what ends each stage
and who decides, is [METHODOLOGY.md](METHODOLOGY.md).

## Branches

| Branch | Who moves it | How |
|---|---|---|
| `dev` | owner | merges PRs from agent branches; PRs require Gate, Stack and API compatibility checks |
| `main` | automation | only `release-stable.yml` workflow (fast-forward to a green `dev`, plus tags) |
| `agent/<TASK-ID>-<slug>` | one agent | commits in its own worktree; never pushed |

Pushes from linked worktrees and `agent/*` branches are refused twice: the worktree's
`remote.origin.pushurl` points nowhere, and `.githooks/pre-push` blocks them. Direct pushes to
`main` and `dev` are blocked by GitHub rulesets; `dev` moves only via pull request, `main` moves
only via the `release-stable.yml` workflow.

## Release channels

| Channel | Branch | Tags | Images | Audience |
|---|---|---|---|---|
| Stable | `main` | `vX.Y.Z`, `kit/vX.Y.Z`, `drivers/<name>/vX.Y.Z` | `:X.Y.Z`, `:X.Y`, `:latest` | Production users |
| Beta | `dev` | `vX.Y.Z-beta.N`, `kit/vX.Y.Z-beta.N`, `drivers/<name>/vX.Y.Z-beta.N` | `:beta`, `:X.Y.Z-beta.N`, `:sha-<short>` | Early adopters, testing |

### Beta channel (`dev`)

Every push to `dev` that passes CI (Gate + Stack smoke test) may publish a beta
prerelease:

1. **Version**: the base is the next minor above the newest stable `v1.x` tag (patch numbers are
   skipped); until a stable `v1.x` tag exists the base is `v1.0.0`, and `v0.x` tags are ignored.
   The suffix is `-beta.N` where N is one more than the highest existing `-beta.N` tag for that
   base (e.g., `v1.0.0-beta.1`, `v1.0.0-beta.2`, ...). Betas sort below their release. A re-run
   for the same commit is skipped: a beta tag for that commit already exists.
2. **Detached release commit**: a temporary commit is created with all driver `go.mod` files
   updated to require `kit` at the beta version. This commit is not on any branch; tags point
   directly to it.
3. **Verification**: the commit is built with `GOWORK=off` as a consumer would.
4. **Tags**: all module tags are created on the detached commit and pushed atomically:
   repository tag `vX.Y.Z-beta.N`, `kit/vX.Y.Z-beta.N`, `drivers/<name>/vX.Y.Z-beta.N`.
5. **Release workflow**: the tags are pushed with a GitHub App token (docs/CI_CD_AND_HOOKS.md), then the job dispatches
   `release.yml` explicitly with the tag (`gh workflow run release.yml --ref <tag> -f tag=<tag>`), because
   GitHub skips push events when more than three tags are pushed at once. `release.yml`
   creates the GitHub prerelease and calls `images.yml` for `:beta` (moving),
   `:X.Y.Z-beta.N` (immutable) and `:sha-<short>`.
6. **Dry run**: the workflow supports `dry_run` (default true) and only publishes when
   the repository variable `BETA_PUBLISH` is `true`. The first real tag is effectively
   permanent (Go module proxy caches it), so verify thoroughly in a fork first.

### Stable channel (`main`)

Stable releases are triggered manually via the `release-stable.yml` workflow
(`workflow_dispatch` with the version, `environment: release` with the owner as required
reviewer):

1. **Pre-checks**: same as `scripts/release.sh` (on `dev`, clean, equal to `origin/dev`,
   stamped, CHANGELOG section present, drivers requiring an existing kit version no newer
   than this release, `main` fast-forwardable).
2. **Tag and push**: tags `vX.Y.Z`, `kit/vX.Y.Z`, `drivers/<name>/vX.Y.Z` are created on the
   current `dev` commit, then `main` is fast-forwarded to `dev` and all tags are pushed
   atomically.
3. **Release workflow**: after `release.sh` pushes the tags (one for the repository, one per
   tagged module), the workflow dispatches `release.yml` explicitly with the version (GitHub
   skips push events for more than three tags). It creates the GitHub release from the version's `CHANGELOG.md` section and calls
   `images.yml` for `:X.Y.Z`, `:X.Y`, `:latest` (plus provenance attestations). `:latest`
   never points at a prerelease.

## A task, start to finish

1. Owner: `make worktree-new TASK=WEFT-12 SLUG=bus-metrics` (creates `../weft-wt/WEFT-12`).
2. Agent, in that worktree:
   - read `AI_CONTEXT.md`, then the docs the change touches;
   - change code and tests;
   - `make check` → `make commit FILES="..." MSG="feat(WEFT-12): ..."` per logical change;
   - write `docs/worklog/WEFT-12.md` (template in `docs/worklog/README.md`): what changed, decisions,
     questions, literal gate output.
3. Owner: review, create PR from `agent/WEFT-12-bus-metrics` to `dev`, wait for CI (Gate, Stack
   smoke test, API compatibility), merge (merge commit style: 'merge: ... (#N)'), `git checkout dev && git pull origin dev`,
   fold the worklog into `CHANGELOG.md` / `AI_CONTEXT.md`, `make check`, `make worktree-remove TASK=WEFT-12`.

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
| `drivers/redis`, `drivers/mongo`, `drivers/otlp`, `drivers/grpc` | `drivers/<name>/vX.Y.Z` | `kit` at the lowest version it works with | one module per backend (ADR 0005) |
| `services`, `examples/orders`, `ports/saas-chat`, `ports/saas-notification`, `ports/saas-gateway`, `ports/saas-auth`, `ports/saas-user` | never | `kit` at the highest version a driver requires (`v0.0.0` before the first release), drivers at `v0.0.0`, plus `replace` | applications, built from this repository (Dockerfile, go.work); not installable and not versioned as modules. `make kit-version` raises their kit requirement so `go mod tidy` stays clean |
| `tools/weft` | `tools/weft/vX.Y.Z` | nothing | the CLI: `go install github.com/omarmaarouf18/weft/tools/weft@vX.Y.Z`. A weft built from tag vX.Y.Z generates services that require kit and the drivers at vX.Y.Z, so the three are always tagged together (`scripts/modules.sh --tagged`). It must never get a `replace` directive, because `go install pkg@version` refuses a module that has one |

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
     exist, the clean-room consumer test proves it (see "Consumer test"): a fresh module that
     requires `drivers/<name>@<version>` alone resolves the kit floor and builds it.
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

## Consumer test

The workspace hides what a user sees: `go.work` and the `replace` directives make every module build
against its neighbours. `scripts/consumer-test.sh` does what a user does, in a scratch directory
outside the repository with `GOWORK=off` and the Go version of `tools/versions.env`:

1. For `kit` and for each driver on its own: a fresh module that imports it, `go get`, `go mod tidy`,
   `go build <module>/...`. A driver alone pulls the kit version its `go.mod` names, so this proves
   the driver compiles against its kit floor (rule 4 above). Tag mode also asserts that the kit it
   resolved is exactly the floor in the driver's `go.mod`, and nothing newer.
2. A minimal service (`service.Main` with the redis, mongo, otlp and grpc drivers, one route) in a
   fresh module that requires every library module: `go build`, `go vet`, `go test -race`, then the binary
   runs (`-check-env`, `/healthz`, `/hello`, `-healthcheck`).

```sh
scripts/consumer-test.sh v1.0.0          # tag mode: public proxy and checksum database, nothing local
scripts/consumer-test.sh --ref <commit>  # ref mode: a commit, branch or tag of the upstream repository
make consumer-test REF=<commit>          # the same, from make
```

Tag mode is the real proof and needs the tags to exist. Ref mode fetches the weft modules straight
from GitHub at that commit (a pseudo-version) and is for the times before a tag exists. A kit
version that a driver names but that is not a tag (the `v0.0.0` placeholder before the first
release, or the version a release PR is about to create) cannot be fetched, so ref mode maps it to
the kit at the same commit with a consumer-side `replace` and prints a `NOTE`. Everything else is
real: an existing tag is used as is, and a driver that needs a kit API newer than its floor fails.
The commit must be pushed. The release fetches the tags through the public proxy, which can lag a
few minutes behind a push; the script retries (`CONSUMER_TEST_RETRIES`, `CONSUMER_TEST_RETRY_SLEEP`).

Where it runs (`.github/workflows/consumer-test.yml`, `release-stable.yml`):

| When | Mode | What a failure does |
|---|---|---|
| nightly | `--ref dev`, and the newest `vX.Y.Z[-pre]` tag in tag mode (skipped while none exists) | the nightly run fails |
| pull request that changes the script, the workflow, a `go.mod`, `semver.sh` or `modules.sh` | `--ref <PR head>` | the check fails |
| `release-stable.yml`, before `scripts/release.sh` | `--ref <commit to release>` | **no tag is created** |
| `release-stable.yml`, after the tags are pushed | tag mode, the released version | the workflow stops before the GitHub release and the images are created; the tags stay (never move a tag), so the fix is the next patch |
| manual: Actions, Consumer test | a `version` (release candidates: run it with the rc tag) or a `ref` | the run fails |

Release tags are pushed all at once, more than three of them, and GitHub then sends no push
events, so there is no tag trigger. `scripts/release.sh` itself does not run the test: `make release-dry-run` calls it against
a local bare remote the proxy cannot see. The workflow runs the test around it instead.

## Releases

### Stable release (owner)

1. Move the "Unreleased" notes in `CHANGELOG.md` under `## vX.Y.Z`. If this is the first release, or a
   driver now needs a kit API that is new in this release, run `make kit-version VERSION=vX.Y.Z`
   (add `DRIVERS="redis"` to raise a named driver); a plain patch release needs no driver change
   (see "Module versions"). Then `make check`, commit, create PR to `dev`, wait for CI, merge PR.
2. Trigger the `release-stable.yml` workflow with the version. It runs the checks, fast-forwards
   `main` to `dev`, and pushes the tags atomically.
3. GitHub builds the images (`images.yml`) and the release (`release.yml`) from the tag.

Projects then use `go get github.com/omarmaarouf18/weft/kit@vX.Y.Z` (plus the drivers they need) and the images
`ghcr.io/omarmaarouf18/weft-<service>:X.Y.Z`.

### Release candidate (owner)

`v1.0.0-rc.1` (and any later `-rc.N`) is cut with the same `release-stable.yml` workflow and the version
`v1.0.0-rc.1`. It tags the `dev` commit the way a stable release does (the repository tag and one
tag per module, so `go get github.com/omarmaarouf18/weft/kit@v1.0.0-rc.1` works), runs the same gate and
consumer tests, and creates a GitHub prerelease, but it **does not move `main`**: the stable channel
keeps serving the last stable release while the candidate bakes. Its changelog section is the one of the
release it is a candidate for (`## v1.0.0`). `:latest` never points at it. Only `-rc.N` is cut this
way; betas stay automatic. `make release-dry-run` rehearses it, including that `main` stays put.

### Go/no-go for v1.0.0

v1.0.0 ships because the evidence below says so, not because a date arrived. The tracker is #5; the
decision, with the date, the rc commit and links to each item, is written there as a comment.

**Before the candidate** (all on `dev`, at the commit that will be tagged):
1. Every issue labelled `P0: blocks v1.0` is closed, except the ones only the candidate or the release
   can close: the soak (#40), the release-candidate process (#30), the first tagged release (#26) and
   the tracker (#5). Check: `gh issue list --label "P0: blocks v1.0" --state open` prints no other
   issue.
2. CI is green on that commit: Gate (`make check`), API compatibility, Stack smoke test, Go floor.
3. The clean-room consumer test passes on that commit: `make consumer-test REF=<commit>`.
4. The repository settings in SECURITY.md's checklist (#42) are done.
5. `CHANGELOG.md` has the final `## v1.0.0` section and `docs/UPGRADING.md` is complete.

**The candidate:** run Release Stable with `v1.0.0-rc.1`. The consumer test of the released tags must
pass. Then it bakes for **14 days** in one of the owner's real projects, on production settings, with the
real Redis and MongoDB. During the bake:
- the project builds against `@v1.0.0-rc.1` for kit, drivers and the `weft` command, and starts clean
  with `-check-env`;
- at least one key rotation (token signing keys, per [OPERATIONS.md](OPERATIONS.md#rotating-keys)) and
  one rolling restart or deploy happen while it serves traffic;
- `/readyz`, the metrics and the logs are watched; anything unexpected becomes an issue, labelled
  `bug`, in the `v1.0.0` milestone, with "rc" in the title, the same day.

**Findings and the clock:** a bug in a frozen surface (anything in COMPATIBILITY.md section 2) is
fixed on `dev`, released as `-rc.2`, and the 14 days start again. A fix that touches no frozen surface
(a docs change, a test, an internal fix) does not restart the clock; it goes into the final release and
is named in the decision.

**No-go** if, at the end of the bake: a P0 bug is open, a security advisory is open, any finding is
unexplained, or the project had to change its own code to take the candidate. Say which, fix it, and
cut the next candidate.

**Before the go:** one [outside trial](OUTSIDE_TRIAL.md) of the candidate has passed (owner's decision of
2026-12-23; [METHODOLOGY.md](METHODOLOGY.md), stage 7), the levels in its table are updated from the evidence, the production run of `ports/saas-chat` on the candidate is recorded (#40), the
owner has decided on an external security review (#47), and every open `P1` is listed with a decision
to ship or defer it.

**Go:** the owner records the decision on #5, then runs Release Stable with `v1.0.0`. That is the only
step that moves `main`.

### Beta release (automatic)

1. Merge any PR to `dev` that passes CI.
2. If `BETA_PUBLISH=true`, the `publish-beta` job in `ci.yml` computes the next beta version, creates
   a detached release commit, and pushes the tags atomically with a GitHub App token. It then
   dispatches `release.yml` explicitly with the tag (`gh workflow run ... --ref <tag> -f tag=<tag>`), because
   GitHub skips push events when more than three tags are pushed at once. `release.yml` creates
   the GitHub prerelease and the `:beta` images.

## Reports

Every task report contains `git log --oneline dev..HEAD`, `git diff --stat dev..HEAD`, each
verification command with its literal output, and a list of anything not verified with the reason.
Never write output that was not captured.
