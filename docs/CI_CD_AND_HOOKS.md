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
| go-upgrade-tests | `scripts/go-upgrade_test.sh` | a regression in the Go upgrade gate scripts (needs benchstat; offline without it: skipped locally, CI always blocks) |
| gosec | per module | any finding (justified exceptions use `#nosec <rule> -- reason`) |
| govulncheck | `scripts/govulncheck-module.sh` | any vulnerability reachable from this repo's code, stdlib included (database unreachable locally: warning; CI always blocks) |
| gitleaks | `scripts/gitleaks-scan.sh` | any secret (values are always redacted) |
| actionlint | workflows | any finding (local: only if installed) |
| compose-validate | `scripts/compose-validate.sh` | invalid compose (local: only if Docker exists) |

In CI the gate job also starts MongoDB and Redis service containers and sets `TEST_MONGO_URI` and
`TEST_REDIS_URI`, so the tests that need a real server run there (the Redis driver's `TestReal*`:
the conformance suites, stream trimming and claiming, blocking reads past the read timeout, a stalled
server, dropped connections). Locally they are skipped unless you set the variables, for example
`TEST_REDIS_URI=redis://localhost:6379/15 go test ./drivers/redis/` (the tests flush that database).

CI adds a **stack smoke test**: it builds every image, starts `deploy/docker-compose.yml`, waits for
every container health check (`/app -healthcheck`), and runs `scripts/smoke.sh` through the gateway.

## Workflows

| File | Trigger | What |
|---|---|---|
| `ci.yml` | push to dev/main, pull requests, workflow_dispatch | gate, pushed-range secret scan, stack smoke test, **publish-beta** job (after Gate + Stack on push to dev; pushes tags then dispatches `release.yml`) |
| `images.yml` | `workflow_call` (from `release.yml`), workflow_dispatch | build and push `ghcr.io/<owner>/weft-<service>` with provenance; checks out the `tag` input; `flavor: beta`: `:beta`, `:1.0.0-beta.N` (no `v`), `:sha-<short>`; `flavor: prerelease`: `:1.0.0-<pre>`, `:sha-<short>`; `flavor: stable`: `:1.0.0`, `:1.0`, `:latest`; `flavor: main` (manual): `:sha-<short>` only |
| `release.yml` | `v*` tags, workflow_dispatch (tag input) | determines `beta`/`prerelease`/`stable`, checks out the tag, creates the GitHub release (stable from CHANGELOG; pre-releases from Unreleased + commits, as prereleases), then calls `images.yml` as a job |
| `release-stable.yml` | workflow_dispatch (version input) | stable release under protection: validates the version, runs the gate in the same job, calls `scripts/release.sh` (fast-forwards `main`, pushes tags with a GitHub App token), then dispatches `release.yml` with the version |
| `consumer-test.yml` | nightly cron, pull requests touching the script or a `go.mod`, workflow_dispatch (version or ref) | clean-room consumer test: a fresh module outside the repo `go get`s kit and each driver, builds and runs a minimal service (`scripts/consumer-test.sh`, docs/WORKFLOW.md "Consumer test"); `release-stable.yml` runs the same script before the tags (the commit) and after them (the tags) |
| `go-upgrade.yml` | weekly cron, `workflow_dispatch` | discover stable Go (>= 14d old), run gate + fail-closed + `benchstat`, open PR |
| `dependabot.yml` | weekly | Go modules, Actions and base images, grouped, targeting `dev` |

Actions are pinned to full commit SHAs with the version in a comment; dependabot keeps them current.

### Beta publish job (`ci.yml`)

The `publish-beta` job runs after `gate` and `stack` on push to `dev` (not on PR). It:
1. Computes the next beta version (highest `vX.Y.Z-beta.N` + 1; base `v1.0.0` until a stable `v1.x` tag exists, `v0.x` ignored)
2. Creates a detached release commit with `kit-version.sh`
3. Verifies with a `GOWORK=off` build of every library module
4. Tags all modules atomically (`vX.Y.Z-beta.N`, `kit/...`, `drivers/...`)
5. Pushes the tags with a short-lived token of the weft GitHub App (see [GitHub App](#github-app)), then dispatches `release.yml` explicitly with the tag (`gh workflow run release.yml -f tag=...`); GitHub skips push events when more than three tags are pushed at once, and a release pushes five

Controlled by:
- Repository variable `BETA_PUBLISH` (default false → dry run)
- `workflow_dispatch` with `dry_run` input (default true)

### Stable release workflow (`release-stable.yml`)

Manual trigger with version input. Runs in `release` environment with owner as required reviewer.
Validates the version, runs `scripts/gate.sh` in the same job (so the stamp matches the tree),
then calls `scripts/release.sh` (pre-checks, tag repo+libs, atomic push main+tags with a
GitHub App token). It then dispatches `release.yml` with the version, because GitHub skips push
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

Bypass actors are `RepositoryRole:Admin` (actor_id 5) plus, on `main.json` and `tags.json`, the weft
GitHub App (`actor_type: Integration`). The App's numeric ID is not stored in the repository:
`scripts/apply-rulesets.sh` adds it when you run it with `WEFT_APP_ID=<App ID>` (see
[GitHub App](#github-app)). Without it only admins bypass, and the release workflows are refused.
The `release` environment is created by `scripts/apply-rulesets.sh` with the repository owner as
required reviewer.

The explicit `gh workflow run` steps use `github.token`; their jobs grant `actions: write` for it
(`workflow_dispatch` is the one event `github.token` may trigger). The GitHub App token is only
needed for pushing tags and `main`, to bypass their rulesets.

## GitHub App

Release and Go-upgrade automation push as one GitHub App instead of a personal access token, so no
long-lived token tied to a person exists. Each job mints an installation token with
`actions/create-github-app-token` (pinned by SHA), limited to this repository and to the permissions
that job needs, and the action revokes it when the job ends.

| Workflow | Job | Token permissions | Why |
|---|---|---|---|
| `ci.yml` | `publish-beta` (live runs only) | Contents: write | push the five beta tags past the tag ruleset |
| `release-stable.yml` | `release` | Contents: write, Workflows: write | fast-forward `main` (its range changes `.github/workflows/*`) and push tags |
| `go-upgrade.yml` | `open-pr` | Contents, Pull requests, Workflows: write | push `auto/go-*` (the bump rewrites workflow `go-version` lines) and open the PR; a PR opened with an App token starts `ci.yml` |

Dry runs and every other job use `github.token` only and never touch the App.

### One-time setup

1. **Create the App.** GitHub, Settings, Developer settings, GitHub Apps, New GitHub App
   (<https://github.com/settings/apps/new>).
   - GitHub App name: unique, for example `weft-release-bot`. Homepage URL: this repository's URL.
   - Webhook: untick **Active** (no webhook is needed).
   - Repository permissions: **Contents** Read and write, **Pull requests** Read and write,
     **Workflows** Read and write. **Metadata** (Read-only) is added automatically. Nothing else.
   - Where can this GitHub App be installed: **Only on this account**.
2. **Note the IDs.** On the App's settings page copy the **Client ID** (starts with `Iv`) and the
   **App ID** (a number). They are different values.
3. **Generate a private key** (same page, Private keys, Generate a private key). GitHub downloads a
   `.pem` file; this is the only copy.
4. **Install the App.** Install App, choose your account, Only select repositories, `weft`.
5. **Store the credentials**, then delete the `.pem` from your machine:
   ```bash
   gh variable set WEFT_APP_CLIENT_ID --body "<Client ID>"
   gh secret set WEFT_APP_PRIVATE_KEY < ~/Downloads/<app-name>.<date>.private-key.pem
   ```
   (or in the repository: Settings, Secrets and variables, Actions: variable `WEFT_APP_CLIENT_ID`,
   secret `WEFT_APP_PRIVATE_KEY` with the whole PEM including the `BEGIN` and `END` lines).
6. **Let the App bypass the rulesets** (the App must be installed first):
   ```bash
   WEFT_APP_ID=<App ID> bash scripts/apply-rulesets.sh
   ```
7. **Check it** with a dry run: Actions, Go upgrade, Run workflow on `dev` with `dry_run=false`
   fails fast with a clear message if the variable or secret is missing; `ci.yml` does the same for
   a real beta publish (`BETA_PUBLISH=true`).

To rotate the key, generate a new private key, update `WEFT_APP_PRIVATE_KEY`, then delete the old key
on the App's page. To stop all release automation at once, suspend the App.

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

## Go toolchain upgrades

`.github/workflows/go-upgrade.yml` and `scripts/go-upgrade.sh` automate Go toolchain bumps:

1. **Discovery (`select`)**: checks `https://go.dev/dl/?mode=json&include=all` for the newest stable
   Go release at least `MIN_RELEASE_AGE_DAYS` (14) days old (using the `Last-Modified` header of the
   source archive). A release whose archive has no `Last-Modified` header is skipped, never
   accepted. If nothing newer than `GO_VERSION` qualifies, the workflow exits quietly. A network or
   server error while checking is a failure, not "nothing to do".
2. **Apply (`apply`)**: updates `GO_VERSION` in `tools/versions.env`, every `toolchain` directive in
   `go.work` and all `go.mod` files, hardcoded `go-version:` entries in `.github/workflows/*.yml`, and
   `FROM golang:...` in `Dockerfile`. The `go` directive of library modules (`kit`, `drivers/*`) is
   never raised. Dependabot ignores the `golang` Docker image so unvetted bumps do not bypass this
   gate.
3. **Gate (`run`)**: runs four stages in order and stops on the first failure:
   - `scripts/check-versions.sh`
   - `scripts/gate.sh` under `GOTOOLCHAIN=go<candidate>` (a gate stage that reports `skipped`, for
     example actionlint or compose without the tool, fails a real run; a dry run records it)
   - fail-closed tests (`scripts/fail-closed.sh` or `TestFailClosed*`)
   - interleaved benchmarks (`-count=10`, alternating current and candidate toolchains, and which
     one goes first, on the same runner and commit) compared with `benchstat`
4. **Regression threshold**: any benchmark statistically slower (`benchstat` `p < 0.05`) by more than
   `10%` fails the upgrade. Tune `BENCH_MAX_SLOWDOWN_PCT`, `BENCH_ALPHA`, `BENCH_COUNT`, or
   `MIN_RELEASE_AGE_DAYS` at the top of `scripts/go-upgrade.sh`.
5. **Outcome**: if all stages pass (and `dry_run` is `false`), the `open-pr` job checks out the
   evaluated commit, pushes `auto/go-X.Y.Z` and opens `build: bump Go to X.Y.Z` targeting `dev` for
   human review. If any stage fails, no PR is opened, the failing stage and `benchstat` table are
   written to the job summary, and the outputs are saved as the `go-upgrade-report` artifact.

A missing stage never passes silently. Until the fail-closed (#35) and benchmark (#39) suites exist,
only dry runs can succeed: scheduled runs are always dry runs, and a manual run with
`dry_run=false` fails at the first missing stage. The stage table marks each missing stage `PENDING`.
When those issues merge, change the scheduled mode in `go-upgrade.yml` (step "Resolve dry-run mode")
and the `dry_run` input default.

To force or dry-run a candidate manually, run the **Go upgrade** workflow via `workflow_dispatch`
with `go_version` (e.g. `1.27.4`) and `dry_run` (`true` by default). `dry_run=false` is accepted only
when run on `dev`.

### One-time setup for the PR step

Opening the PR needs the weft GitHub App ([GitHub App](#github-app)): the repository variable
`WEFT_APP_CLIENT_ID` and the secret `WEFT_APP_PRIVATE_KEY`. The `open-pr` job mints a token with
**Contents**, **Pull requests** and **Workflows** write. The default `GITHUB_TOKEN` cannot be used,
because GitHub refuses any push that changes `.github/workflows/*` and this bump rewrites the
`go-version` lines. A run with `dry_run=false` and no App configured fails immediately with that
message. As a bonus, a PR opened with the App token triggers `ci.yml` like any other PR, so a
required CI check can report on it.

### Tests

`scripts/go-upgrade_test.sh` runs as a gate stage. It covers discovery (14-day rule, missing dates,
rc versions, network errors), `apply` (library `go` directives untouched), `bench-compare`
(threshold, noise, package names) and `run` stopping at each failing stage with a stub gate and a
fake `go`. It needs `benchstat`; offline without it, those tests print `SKIPPED` locally and fail in
CI.

## Bumping a tool

Edit `tools/versions.env` (pin rule: a release at least 14 days old) for `GOSEC_VERSION`,
`GOSEC_XTOOLS_VERSION`, `GOVULNCHECK_VERSION`, `GITLEAKS_VERSION`, or `BENCHSTAT_VERSION`. Go
toolchain upgrades are handled automatically by `go-upgrade.yml` above.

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
