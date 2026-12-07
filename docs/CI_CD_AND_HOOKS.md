# CI/CD and hooks

## One gate, two places

`scripts/gate.sh` is the gate. Locally it runs through `make check` (and the pre-push hook when the
tree has no stamp); on GitHub it runs in `.github/workflows/ci.yml`. Both read tool versions from
`tools/versions.env` and build the tools with `scripts/install-tools.sh`.

| Stage | Script / command | Blocks on |
|---|---|---|
| versions | `scripts/check-versions.sh` | Go version drift between versions.env, go.work, go.mod files, workflows, Dockerfile |
| gofmt | `gofmt -l` | any unformatted file |
| tidy | `go mod tidy -diff` per module | go.mod/go.sum out of date (offline locally: warning; CI always blocks) |
| build-vet | `go build`, `go vet` | any error |
| test | `go test -race -count=1` | any failure or data race |
| weft-smoke | generate a service in a temp copy, vet and test it | generator output that does not build or pass |
| release-dry-run | `scripts/release-dry-run.sh --no-consumer`: `kit-version.sh` and `release.sh` in a throwaway clone with a local bare remote | a release that tags the wrong modules, a driver requirement the release script accepts or refuses wrongly (docs/WORKFLOW.md, Module versions) |
| gosec | per module | any finding (justified exceptions use `#nosec <rule> -- reason`) |
| govulncheck | `scripts/govulncheck-module.sh` | any vulnerability reachable from this repo's code, stdlib included (database unreachable locally: warning; CI always blocks) |
| gitleaks | `scripts/gitleaks-scan.sh` | any secret (values are always redacted) |
| actionlint | workflows | any finding (local: only if installed) |
| compose-validate | `scripts/compose-validate.sh` | invalid compose (local: only if Docker exists) |

CI adds a **stack smoke test**: it builds every image, starts `deploy/docker-compose.yml`, waits for
every container health check (`/app -healthcheck`), and runs `scripts/smoke.sh` through the gateway.

## Workflows

| File | Trigger | What |
|---|---|---|
| `ci.yml` | push to dev/main, pull requests, workflow_dispatch | gate, pushed-range secret scan, stack smoke test, **publish-beta** job (after Gate + Stack on push to dev) |
| `images.yml` | push to main, `v*` tags, **workflow_call** | build and push `ghcr.io/<owner>/weft-<service>` with provenance; from `dev` (via publish-beta): `:beta`, `:X.Y.Z-beta.N`, `:sha-<short>`; from stable tag: `:X.Y.Z`, `:X.Y`, `:latest`; from pre-release tag: `:X.Y.Z-*`, `:sha-<short>`; from `main`: `:sha-<short>` only |
| `release.yml` | `v*` tags | GitHub release: stable tags from CHANGELOG section; pre-release tags (`-beta.N`, `-rc.N`) from Unreleased + commits, as prereleases |
| `release-stable.yml` | workflow_dispatch (version input) | stable release under protection: calls `scripts/release.sh`, fast-forwards `main`, pushes tags, creates GitHub release and images |
| `dependabot.yml` | weekly | Go modules, Actions and base images, grouped, targeting `dev` |

Actions are pinned to full commit SHAs with the version in a comment; dependabot keeps them current.

### Beta publish job (`ci.yml`)

The `publish-beta` job runs after `gate` and `stack` on push to `dev` (not on PR). It:
1. Computes the next beta version (highest `vX.Y.Z-beta.N` + 1)
2. Creates a detached release commit with `kit-version.sh`
3. Verifies with `GOWORK=off` build
4. Tags all modules atomically (`vX.Y.Z-beta.N`, `kit/...`, `drivers/...`)
5. Creates a GitHub prerelease
6. Calls `images.yml` via `workflow_call` for `:beta` images

Controlled by:
- Repository variable `BETA_PUBLISH` (default false → dry run)
- `workflow_dispatch` with `dry_run` input (default true)

### Stable release workflow (`release-stable.yml`)

Manual trigger with version input. Runs in `release` environment with owner as required reviewer.
Calls `scripts/release.sh` (pre-checks, tag repo+libs, atomic push main+tags), then creates
GitHub release and calls `images.yml` for stable images.

### Images workflow (`images.yml`)

Now supports `workflow_call` with `tag` and `flavor` inputs:
- `flavor: beta` (from publish-beta): `:beta`, `:X.Y.Z-beta.N`, `:sha-<short>`
- `flavor: prerelease` (from tag push `-beta/-rc`): `:X.Y.Z-*`, `:sha-<short>`
- `flavor: stable` (from tag push stable): `:X.Y.Z`, `:X.Y`, `:latest` + provenance
- `flavor: main` (from push to main): `:sha-<short>` only

`:latest` only set for stable releases (`flavor: stable`).

## Rulesets (Branch/Tag Protection)

Rulesets are stored as code under `.github/rulesets/*.json` and applied idempotently by
`scripts/apply-rulesets.sh` (run once by the owner with admin access after merging the PR
that adds the ruleset files).

| Ruleset | Target | Protection |
|---|---|---|
| `dev.json` | `dev` branch | PR required, required status checks: `Gate`, `Stack smoke test` (and API check when #13 exists), no force pushes, no deletion |
| `main.json` | `main` branch | no direct pushes; updated only by `release-stable.yml` workflow; no force pushes, no deletion |
| `tags.json` | `v*`, `kit/v*`, `drivers/*/v*` tags | creation restricted to release automation and owner; no update, no deletion |

Bypass actors use `RepositoryRole:Admin` (actor_id: 0) for now. For production, replace with a
GitHub App or fine-grained PAT stored in `RELEASE_TOKEN` secret. The `release` environment in
`release-stable.yml` requires omar as a reviewer.

## Hooks

`make setup` (run by every make target that commits or pushes) sets `core.hooksPath=.githooks`.

- `pre-commit`: refuses a commit whose tree has no passing stamp (merges and reverts are exempt; they
  are covered by the pre-push gate and CI).
- `pre-push`: refuses pushes from worktrees and `agent/*` branches, refuses direct pushes to
  protected branches (`main`, `dev`), skips the gate for delete-only pushes, and otherwise runs the
  gate unless the exact working tree already has a stamp.

## Updating dependencies

`bash scripts/update-deps.sh` (needs network) upgrades every module with `go get -u`, applies the
pins it documents, tidies, and runs the version guard. Then `make check` and commit the go.mod and
go.sum changes. Dependabot opens the same updates weekly as pull requests.

## Bumping a tool

Edit `tools/versions.env` (pin rule: a release at least 14 days old). For `GO_VERSION`, also update the
lines `scripts/check-versions.sh` then reports (go.mod files, workflows, Dockerfile).

## Dry-running the beta publish

The `publish-beta` job in `ci.yml` defaults to `dry_run=true` (controlled by the `BETA_PUBLISH`
repository variable). To test:

1. Leave `BETA_PUBLISH` unset or set to `false` in repository settings → Variables → Actions.
2. Push to `dev` or merge a PR; the job will run and print the version, tags, and images
   it *would* create without pushing anything.
3. Review the job summary. When satisfied, set `BETA_PUBLISH=true` to enable real publishing.

Or run the workflow manually: Actions → CI → Run workflow → `dry_run: false`.

The first real beta tag is effectively permanent (cached by the Go module proxy), so verify
thoroughly in a fork first.
