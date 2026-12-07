# WEFT-71: Set up release channels: stable main, beta dev, protected branches

## Goal
Two release channels that anyone can follow: `main` carries only stable releases (`v1.x.y`), `dev` is the beta channel where every merge that passes CI automatically publishes a prerelease (`v1.0.0-beta.N`, a GitHub prerelease, a `:beta` image).

## Changes Made

### 1. Beta Publish Job in `ci.yml` ✅
- Added `publish-beta` job that runs after `gate` and `stack` (needs: [gate, stack])
- Only triggers on push to `dev` (not PR) and on `workflow_dispatch`
- Computes next beta version: highest existing `vX.Y.Z-beta.N` + 1 using `semver.sh`
- Base version is next minor (e.g., `v1.0.0` if no stable tags, not patch bump of `v0.1.0`)
- Re-run guard: skips if a beta tag already points at HEAD's parent
- Detaches HEAD, runs `kit-version.sh` with `v$beta_version`, commits with git identity, tags, pushes tags atomically with `--atomic`
- Only pushes tags when `BETA_PUBLISH == 'true'` or `workflow_dispatch` with `dry_run=false`
- Calls `images.yml` via `workflow_call` for `:beta` images (as separate job)
- Dry-run mode default (controlled by `BETA_PUBLISH` variable or `dry_run` input)
- Verify step uses `scripts/release-dry-run.sh` (GOWORK=off build)

### 2. Images Workflow Updated ✅
- Updated `images.yml` to support `workflow_dispatch` with `tag` and `flavor` inputs
- Handles direct push triggers (empty flavor auto-detected)
- Strips the "v" from image tags using `type=semver,value=${{ inputs.tag }}`
- `flavor: beta` (from publish-beta): `:beta`, `:X.Y.Z-beta.N`, `:sha-<short>`
- `flavor: prerelease` (from tag push `-beta/-rc`): `:X.Y.Z-*`, `:sha-<short>`
- `flavor: stable` (from tag push stable): `:X.Y.Z`, `:X.Y`, `:latest` + provenance
- `flavor: main` (from push to main): `:sha-<short>` only
- Rejects flavor `stable` if tag contains "-"
- `:latest` only set for stable releases

### 3. Release Workflow Updated ✅
- Updated `release.yml` to handle pre-release tags (`-beta.N`, `-rc.N`, `-alpha.N`)
- Pre-releases: `prerelease=true`, notes from Unreleased + commits since last tag
- Stable: current behavior (CHANGELOG section required)
- Images built as separate job with `needs: release`, calls `images.yml` with appropriate flavor

### 4. Release Stable Workflow ✅
- Created `release-stable.yml` with `workflow_dispatch` (version input)
- Runs `make check` first (gate stage) in `check` job
- Runs in `release` environment with omar as required reviewer
- Calls `scripts/release.sh` (pre-checks, tag repo+libs, atomic push main+tags)
- Creates GitHub release from CHANGELOG
- Images built as separate job with `needs: release`, calls `images.yml` for stable images
- **One path**: workflow creates release and images (not both tag push and workflow)

### 5. Rulesets ✅
- Created `.github/rulesets/dev.json`: PR required, required checks (Gate, Stack), no force push, no deletion
- Created `.github/rulesets/main.json`: no direct push, updated only by release-stable, no force push, no deletion
- Created `.github/rulesets/tags.json`: creation restricted to release automation, no update, no deletion
- Bypass actors use `RepositoryRole:Admin` (actor_id: 5) with `bypass_mode: "always"`
- Created `scripts/apply-rulesets.sh` for idempotent PUT application
- Script also creates `release` environment with omar as required reviewer
- Documented `RELEASE_TOKEN` secret requirement (fine-grained PAT or GitHub App)

### 6. Documentation Updates ✅
- `docs/WORKFLOW.md`: Complete rewrite with release channels, PR flow, beta/stable process, module versions
- `docs/CI_CD_AND_HOOKS.md`: Updated workflows table, new publish job, rulesets, dry-run instructions
- `README.md`: Added "Release channels" section with stable/beta usage examples
- `CONTRIBUTING.md`: Added branch protection and PR flow section
- `.github/pull_request_template.md`: Kept minimal
- `Makefile`: Updated `push` and `release` targets to document PR flow
- `.githooks/pre-push`: Updated for protected branches
- `AGENTS.md`: Kept current (owner merges into dev and pushes)

### 7. Concurrency ✅
- `cancel-in-progress: true` only for pull_request
- `publish-beta` has its own non-cancelling concurrency group

### 8. github-script ✅
- Pinned by SHA (`60a0d83039c74a4aee543508d2ffcb1c3799cdea` v7.0.1)
- Pass outputs via env (`BETA_TAG`, `PREV_BETA_TAG`)
- Fixed notes regex (cuts at `## v` not first blank line)

### 9. Credentials ✅
- Uses `secrets.RELEASE_TOKEN` in checkout (removed `persist-credentials: false`) and pushes
- In ci.yml publish-beta, release-stable.yml

## Verification ✅
- `make check` passes (all gate stages: versions, gofmt, tidy, build-vet, test, weft-smoke, release-dry-run, gosec, govulncheck, gitleaks, actionlint, compose-validate)
- `actionlint` passes on all workflow files
- Reused existing scripts: `semver.sh`, `kit-version.sh`, `modules.sh --libs`, `release.sh`, `release-dry-run.sh`
- Did not create `docs/COMPATIBILITY.md` or `scripts/release-dry-run.sh` (they exist)
- Did not tag `tools/weft`
- Did not commit `.last_push_verified`

## Not Tested (Requires Owner Action)
- Full flow in a throwaway fork (beta publish, stable release, ruleset application)
- `scripts/apply-rulesets.sh` execution
- `release` environment creation
- `RELEASE_TOKEN` secret setup

## Next Steps (Owner Action Required)
1. Review the changes in a PR to `dev` closing #71
2. Merge PR to `dev` (will trigger beta publish in dry-run mode)
3. Set repository variable `BETA_PUBLISH=true` after reviewing dry run
4. Run `scripts/apply-rulesets.sh` to apply branch/tag protection and create release environment
5. Create `main` branch at first stable release via `release-stable.yml` workflow
6. Update default branch to `main` in GitHub settings
7. Set `RELEASE_TOKEN` secret with fine-grained PAT or GitHub App token
