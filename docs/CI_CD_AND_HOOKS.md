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
| `ci.yml` | push to dev/main, pull requests, workflow_dispatch | gate, pushed-range secret scan, stack smoke test, **publish-beta** job (after Gate + Stack on push to dev; pushes tags then dispatches `release.yml`) |
| `images.yml` | `workflow_call` (from `release.yml`), workflow_dispatch | build and push `ghcr.io/<owner>/weft-<service>` with provenance; checks out the `tag` input; `flavor: beta`: `:beta`, `:1.0.0-beta.N` (no `v`), `:sha-<short>`; `flavor: prerelease`: `:1.0.0-<pre>`, `:sha-<short>`; `flavor: stable`: `:1.0.0`, `:1.0`, `:latest`; `flavor: main` (manual): `:sha-<short>` only |
| `release.yml` | `v*` tags, workflow_dispatch (tag input) | determines `beta`/`prerelease`/`stable`, checks out the tag, creates the GitHub release (stable from CHANGELOG; pre-releases from Unreleased + commits, as prereleases), then calls `images.yml` as a job |
| `release-stable.yml` | workflow_dispatch (version input) | stable release under protection: validates the version, runs the gate in the same job, calls `scripts/release.sh` (fast-forwards `main`, pushes tags with `RELEASE_TOKEN`), then dispatches `release.yml` with the version |
| `dependabot.yml` | weekly | Go modules, Actions and base images, grouped, targeting `dev` |

Actions are pinned to full commit SHAs with the version in a comment; dependabot keeps them current.

### Beta publish job (`ci.yml`)

The `publish-beta` job runs after `gate` and `stack` on push to `dev` (not on PR). It:
1. Computes the next beta version (highest `vX.Y.Z-beta.N` + 1; base `v1.0.0` until a stable `v1.x` tag exists, `v0.x` ignored)
2. Creates a detached release commit with `kit-version.sh`
3. Verifies with a `GOWORK=off` build of every library module
4. Tags all modules atomically (`vX.Y.Z-beta.N`, `kit/...`, `drivers/...`)
5. Pushes the tags with `RELEASE_TOKEN`, then dispatches `release.yml` explicitly with the tag (`gh workflow run release.yml -f tag=...`); GitHub skips push events when more than three tags are pushed at once, and a release pushes five

Controlled by:
- Repository variable `BETA_PUBLISH` (default false → dry run)
- `workflow_dispatch` with `dry_run` input (default true)

### Stable release workflow (`release-stable.yml`)

Manual trigger with version input. Runs in `release` environment with owner as required reviewer.
Validates the version, runs `scripts/gate.sh` in the same job (so the stamp matches the tree),
then calls `scripts/release.sh` (pre-checks, tag repo+libs, atomic push main+tags with
`RELEASE_TOKEN`). It then dispatches `release.yml` with the version, because GitHub skips push
events when more than three tags are pushed at once. `release.yml` creates the GitHub release and
the stable images; this workflow does neither itself.

### Images workflow (`images.yml`)

Reusable `workflow_call` with `tag` and `flavor` inputs, plus manual `workflow_dispatch`:
- checks out the `tag` input, so a workflow_dispatch (which runs from the default branch) still
  builds the release commit
- `flavor: beta`: `:beta`, `:1.0.0-beta.N` (the `v` is stripped), `:sha-<short>`
- `flavor: prerelease`: `:1.0.0-<pre>`, `:sha-<short>`
- `flavor: stable`: `:1.0.0`, `:1.0`, `:latest` + provenance
- `flavor: main` (manual dispatch): `:sha-<short>` only

`:latest` is only set for `flavor: stable`, and `flavor: stable` is rejected for a tag containing
`-`. `release.yml` computes the flavor from the pushed tag and calls this workflow as a job.

## Rulesets (Branch/Tag Protection)

Rulesets are stored as code under `.github/rulesets/*.json` and applied idempotently by
`scripts/apply-rulesets.sh` (run once by the owner with admin access after merging the PR
that adds the ruleset files).

| Ruleset | Target | Protection |
|---|---|---|
| `dev.json` | `dev` branch | PR required, required status checks: `Gate`, `Stack smoke test` (and API check when #13 exists), no force pushes, no deletion |
| `main.json` | `main` branch | PR required; the release token bypasses to fast-forward `main` to `dev`; no force pushes, no deletion |
| `tags.json` | `v*`, `kit/v*`, `drivers/*/v*` tags | creation restricted to release automation and owner; no update, no deletion |

Bypass actors use `RepositoryRole:Admin` (actor_id 5). For production, replace with a dedicated
GitHub App (`actor_type: Integration`, the App id) and push with its installation token
(`RELEASE_TOKEN` secret). The `release` environment is created by `scripts/apply-rulesets.sh` with
the repository owner as required reviewer.

The explicit `gh workflow run` steps use `github.token`; their jobs grant `actions: write` for it
(`workflow_dispatch` is the one event `github.token` may trigger). `RELEASE_TOKEN` is only needed for
the tag push, to bypass the tag ruleset.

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

Or run the workflow manually: Actions → CI → Run workflow → `dry_run: false`. The repository
variable `BETA_PUBLISH=true` is still required for a real publish.

The first real beta tag is effectively permanent (cached by the Go module proxy), so verify
thoroughly in a fork first.
