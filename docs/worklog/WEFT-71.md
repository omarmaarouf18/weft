# WEFT-71: Set up release channels: stable main, beta dev, protected branches

## Goal
Two release channels that anyone can follow: `main` carries only stable releases (`v1.x.y`), `dev` is the beta channel where every merge that passes CI automatically publishes a prerelease (`v1.0.0-beta.N`, a GitHub prerelease, a `:beta` image).

## Plan

### 1. Beta publish job in ci.yml
- Add `publish-beta` job after `gate` and `stack` (needs: [gate, stack])
- Only on push to `dev` (not PR)
- `workflow_dispatch` with `dry_run` input (default true)
- Compute next beta version: highest existing `vX.Y.Z-beta.N` + 1
- Detach HEAD, run `kit-version.sh`, commit with git identity, tag, push tags with `--atomic`
- Only push tags when `BETA_PUBLISH == 'true'`
- Call `images.yml` via `workflow_call` for `:beta` images

### 2. Images workflow
- Update `images.yml` to use `workflow_call` from publish-beta
- `:beta` only moves on green commits (from publish-beta)
- `:latest` only on stable tags (no `-` in ref_name)
- Keep `:sha-<short>` for both

### 3. Release workflow
- Update `release.yml` to handle pre-release tags (`-beta.N`, `-rc.N`)
- Pre-releases: prerelease=true, notes from Unreleased + commits
- Stable: current behavior

### 4. Release stable workflow
- `release-stable.yml` with `workflow_dispatch` (version input)
- Call `scripts/release.sh` with version from env
- Drop gate-stamp check (ci already passed)
- Push atomically, create GitHub release and images

### 5. Rulesets
- `.github/rulesets/dev.json`: PR required, required checks (Gate, Stack), no force push, no deletion
- `.github/rulesets/main.json`: no direct push, updated only by release-stable, no force push, no deletion
- `.github/rulesets/tags.json`: creation restricted to release automation, no update, no deletion
- Real bypass actors: GitHub App or PAT secret (document `RELEASE_TOKEN` secret)
- `release` environment with omar as required reviewer
- Use PUT for idempotent apply

### 6. Documentation updates
- `docs/WORKFLOW.md`: branches, channels, version rule, PR flow
- `docs/CI_CD_AND_HOOKS.md`: workflows table, new publish job, how to dry-run
- `README.md`: Stable and beta section
- Keep `make push` / `make release` working
- Keep pre-push main guard

## Files to modify
- `.github/workflows/ci.yml` (add publish-beta job)
- `.github/workflows/images.yml` (workflow_call, tag logic)
- `.github/workflows/release.yml` (pre-release handling)
- `.github/workflows/release-stable.yml` (new)
- `.github/rulesets/*.json` (new)
- `scripts/apply-rulesets.sh` (new)
- `docs/WORKFLOW.md`
- `docs/CI_CD_AND_HOOKS.md`
- `README.md`
- `Makefile` (if needed)
- `.githooks/pre-push` (if needed)

## Verification
- `make check` passes
- `actionlint` passes
- Test in fork first
