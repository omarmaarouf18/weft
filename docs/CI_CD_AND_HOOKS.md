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
| api-check-tests | `scripts/api-check_test.sh` | a regression in the API check script (see below; needs apidiff; offline without it: skipped locally, CI always blocks) |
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

The `mongo` job repeats the MongoDB tests on every supported server version (`make mongo-test`
locally, [Supported platforms](COMPATIBILITY.md#supported-platforms)). Its checks are not in the
required list of the rulesets; a failure still stops the beta publish.

The `otlp` job sends a service's traces to a real OpenTelemetry collector and reads them back (`make otlp-test`
locally, needs Docker). It is not in the required list either.

CI adds an **API compatibility** check (pull requests only, below) and a **stack smoke test** (the `Stack smoke test` job, a required status check on `dev` and
`main`). It builds every image, then runs `scripts/smoke.sh` twice against the real compose stack:

1. **Plain dev stack** (`deploy/docker-compose.yml`): sign-in with a one-time code through the
   gateway, orders, the notification inbox, `/internal/` blocked at the gateway, JWKS (auth publishes
   its key; orders and notification refuse tokens with a random signature, edited claims or no
   signature), refresh-token rotation and reuse detection (reusing a spent refresh token revokes the
   session, and `refresh_token_reuse` is logged), and a WebSocket that the server closes after logout
   and that the logged-out token cannot reopen (`services/e2e/wsprobe`, a small Go client; bash
   cannot watch a socket end).
2. **mTLS stack** (`deploy/docker-compose.mtls.yml` on top, certificates from
   `scripts/smoke-certs.sh`, `MTLS=1`): the same checks through a gateway serving TLS, plus, on the
   real ports of auth, notification and orders: no client certificate or one from another CA is
   refused at the handshake, a peer's certificate cannot reach a public route, the gateway's
   certificate cannot reach an internal route, the gateway's certificate is accepted on public routes
   and a peer's on internal ones, auth's JWKS needs a certificate, and a notification posted with a
   peer certificate reaches the open WebSocket.

The mTLS stack keeps `APP_ENV=local` (the log email provider and the one-time code in the auth log
need it); with all three TLS files set, every listener still demands and verifies a client
certificate, so only the dev conveniences of a service without TLS files stay. The overlay also
gives the gateway a public TLS certificate: a plain public listener next to TLS files fails
`/app -healthcheck`, because the probe then speaks TLS to a plain port. Run it yourself with
`make up-mtls` and `MTLS=1 bash scripts/smoke.sh https://localhost:8080`.

## Workflows

| File | Trigger | What |
|---|---|---|
| `ci.yml` | push to dev/main, pull requests, workflow_dispatch | gate, pushed-range secret scan, API compatibility (pull requests), Go floor (the oldest supported Go and cross builds, `scripts/go-floor.sh`), stack smoke test, MongoDB version matrix (`scripts/mongo-test.sh` on MongoDB 6.0, 7.0, 8.0 and 9.0), OpenTelemetry collector (`scripts/otlp-test.sh`), **publish-beta** job (after Gate + Stack + MongoDB on push to dev; pushes tags then dispatches `release.yml`) |
| `images.yml` | `workflow_call` (from `release.yml`), workflow_dispatch | build and push `ghcr.io/<owner>/weft-<service>` with provenance; checks out the `tag` input; `flavor: beta`: `:beta`, `:1.0.0-beta.N` (no `v`), `:sha-<short>`; `flavor: prerelease`: `:1.0.0-<pre>`, `:sha-<short>`; `flavor: stable`: `:1.0.0`, `:1.0`, `:latest`; `flavor: main` (manual): `:sha-<short>` only |
| `release.yml` | `v*` tags, workflow_dispatch (tag input) | determines `beta`/`prerelease`/`stable`, checks out the tag, creates the GitHub release (stable from CHANGELOG; pre-releases from Unreleased + commits, as prereleases), then calls `images.yml` as a job |
| `release-stable.yml` | workflow_dispatch (version input) | stable release under protection: validates the version, runs the gate in the same job, calls `scripts/release.sh` (fast-forwards `main`, pushes tags with a GitHub App token), then dispatches `release.yml` with the version |
| `consumer-test.yml` | nightly cron, pull requests touching the script or a `go.mod`, workflow_dispatch (version or ref) | clean-room consumer test: a fresh module outside the repo `go get`s kit and each driver, builds and runs a minimal service (`scripts/consumer-test.sh`, docs/WORKFLOW.md "Consumer test"); `release-stable.yml` runs the same script before the tags (the commit) and after them (the tags) |
| `codeql.yml` | push to dev/main, pull requests, weekly cron | CodeQL analysis of the Go modules (built per `go.work` module, `security-extended` queries) and of the workflows; results under Security → Code scanning. GitHub's "default setup" must stay off, because it cannot coexist with this workflow |
| `fuzz.yml` | pull requests (10 s per target), nightly cron (5 min per target), workflow_dispatch (any time per target) | runs every fuzz target in the workspace (`scripts/fuzz.sh`, see "Fuzzing" below); a failing input is uploaded as an artifact |
| `go-upgrade.yml` | daily and Monday cron, `workflow_dispatch` | daily: fix reachable vulnerabilities that have a fix (Go release and dependencies), run the gate, open the PR and optionally auto-merge it; Mondays: routine Go bump (>= 14d old) behind the full gate, dry run for now. The change is recorded and checksummed before the gate runs dependency code; the job that holds the App token verifies the checksum and `scripts/check-upgrade-patch.sh` (version and checksum lines only) before it applies anything |
| `dependabot.yml` | weekly | Go modules, Actions and base images, grouped, targeting `dev` |

Actions are pinned to full commit SHAs with the version in a comment; dependabot keeps them current.

### Fuzzing (`fuzz.yml`)

The parsers that read untrusted input have Go native fuzz targets (`func FuzzX` in a package's
`fuzz_test.go`): tokens, JWKS and key lists (`kit/auth/jwt`), environment values (`kit/config`),
pagination (`kit/httpx`), WebSocket frames (`kit/ws`), stored files (`kit/storage`) and the certificate
name (`kit/tlsx`). Their seeds run in every `go test`, so in the gate too. `scripts/fuzz.sh`
(`make fuzz [PKG=./kit/ws] [FUZZTIME=1m]`) finds every target and generates new inputs; a new target
needs no registration.

When a target fails, Go writes the input to `<package>/testdata/fuzz/<target>/`. In CI, download the
`fuzz-failures` artifact into the repository root, reproduce with `go test ./<package>`, and commit
the file with the fix: it is the regression test. The repository is public, so its logs and artifacts
are too: treat a crash that an outsider can trigger as a security report (`SECURITY.md`).

Packages that own goroutines (`kit/bus`, `kit/ws`, `kit/auth/jwt`) check in `TestMain` that their tests
leave none behind (`go.uber.org/goleak`).

### API compatibility job (`ci.yml`)

`scripts/api-check.sh` runs on every pull request in the `API compatibility` job (and locally as
`make api-check [BASE=<ref>]`). It exports the base commit (the pull request's base, or the merge
base with `origin/dev` locally) with `git archive`, then for `kit` and each driver writes the export
data of both trees with `apidiff -m -w` and compares them with `apidiff -m`. Any incompatible change
that is not listed in `.github/api-breaks.allow` fails the job and names the module and the change;
a module that cannot be loaded fails it too. Additions are listed in the log. The tool is pinned as
`APIDIFF_VERSION` in `tools/versions.env` and built by `scripts/install-tools.sh apidiff`. How to
allow an intended break, and what the check does and does not cover, is in
[COMPATIBILITY.md](COMPATIBILITY.md#the-go-api-check-in-ci). The gate stage `api-check-tests` tests the
script on a throwaway repository; the check itself needs a base, so it is not a gate stage.

### Beta publish job (`ci.yml`)

The `publish-beta` job runs after `gate`, `stack` and `mongo` on push to `dev` (not on PR). It:
1. Computes the next beta version (highest `vX.Y.Z-beta.N` + 1; base `v1.0.0` until a stable `v1.x` tag exists, `v0.x` ignored)
2. Creates a detached release commit with `kit-version.sh`
3. Verifies with a `GOWORK=off` build of every library module
4. Tags all modules atomically (`vX.Y.Z-beta.N`, `kit/...`, `drivers/...`)
5. Pushes the tags with a short-lived token of the weft GitHub App (see [GitHub App](#github-app)), then dispatches `release.yml` explicitly with the tag (`gh workflow run release.yml --ref <tag> -f tag=<tag>`); GitHub skips push events when more than three tags are pushed at once, and a release pushes more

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

A run a person starts, of this workflow or of `release.yml`, waits for the review of the `release`
environment, because it publishes whatever tag and flavor they type. Runs that `ci.yml` and
`release-stable.yml` dispatch (`github-actions[bot]`) do not.

## Rulesets (Branch/Tag Protection)

Rulesets are stored as code under `.github/rulesets/*.json` and applied idempotently by
`scripts/apply-rulesets.sh` (run once by the owner with admin access after merging the PR
that adds the ruleset files).

| Ruleset | Target | Protection |
|---|---|---|
| `dev.json` | `dev` branch | PR required, required status checks: `Gate`, `Stack smoke test`, `API compatibility`, no force pushes, no deletion |
| `main.json` | `main` branch | PR required, required status checks: `Gate`, `Stack smoke test`, `API compatibility`; the release token bypasses to fast-forward `main` to `dev`; no force pushes, no deletion |
| `tags.json` | `v*`, `kit/v*`, `drivers/*/v*`, `tools/weft/v*` tags | creation restricted to release automation and owner; no update, no deletion |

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
| `ci.yml` | `publish-beta` (live runs only) | Contents: write | push the six beta tags past the tag ruleset |
| `release-stable.yml` | `check-app` | Contents: write, Workflows: write | prove the key, the installation and the permissions work before the release is sent for approval; the token is not used |
| `release-stable.yml` | `release` | Contents: write, Workflows: write | fast-forward `main` (its range changes `.github/workflows/*`) and push tags |
| `go-upgrade.yml` | `open-pr` | Contents, Pull requests, Workflows: write | push `auto/*` (a toolchain bump rewrites workflow `go-version` lines), open the PR and enable auto-merge; a PR opened with an App token starts `ci.yml` |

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
   The App's page also shows a `SHA256:` fingerprint next to each key and a client secret; neither is
   the private key.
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

## Go toolchain and dependency upgrades

`.github/workflows/go-upgrade.yml`, `scripts/go-upgrade.sh` and `scripts/vuln-fix.sh` keep the Go
toolchain and the dependencies that carry a security fix up to date without a human in the loop.

### Security fixes (daily, automatic)

A new advisory must not leave every PR red until someone notices. Every day (05:17 UTC) the
workflow:

1. **Scans** (`scripts/vuln-fix.sh scan`): `govulncheck` in every module, using the same
   "reachable from weft code" test as the gate's govulncheck stage. A scan that cannot run (database
   unreachable, load error) fails the job; it never reads as clean.
2. **Plans** (`scripts/go-upgrade.sh plan`): for a standard-library finding the candidate is the Go
   release that fixes it, taken at once (no 14-day wait for a security fix) and never beyond it; for a
   third-party finding the toolchain stays and `go get module@fixed` raises that dependency to
   exactly the fixed version in the module that reported it, then tidies (`scripts/vuln-fix.sh
   apply-deps`). Nothing else is upgraded. A finding with no fixed version yet is listed in the job
   summary and cannot be fixed by the workflow; it stays a red gate until upstream ships a fix.
3. **Runs the gate** on the result with `go-upgrade.sh run --security-fix`: `check-versions`, the full
   `scripts/gate.sh` under the candidate toolchain (including govulncheck, which proves the fix; a
   skipped gate stage fails), and, if they exist, the fail-closed and benchmark suites. A fail-closed
   (#35) or benchmark (#39) suite that does not exist yet is recorded as `NOT PRESENT` in the PR
   instead of failing a security fix; one that exists still blocks.
4. **Opens the PR** (`open-pr`): pushes the rolling branch `auto/security-fix` (rebuilt from the
   current `dev` tip on every run, so it is never behind), applies the exact patch that was evaluated,
   and opens or updates `build: fix reachable vulnerabilities (GO-...)` against `dev`.
5. **Auto-merges** when the repository variable `AUTO_MERGE_UPGRADES` is `true` (see below): GitHub
   merges the PR itself once the dev ruleset's required checks (`Gate`, `Stack smoke test`, `API compatibility`) are green.
   Nothing merges while one of them is red.

If nothing is reachable and fixable, the run ends after the scan in about two minutes.

### Routine Go bumps (Mondays)

Separately, on Mondays and on manual runs, the newest stable Go that is at least `MIN_RELEASE_AGE_DAYS`
(14) days old is evaluated:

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
   evaluated commit, pushes `auto/go-X.Y.Z` and opens `build: bump Go to X.Y.Z` targeting `dev`
   (auto-merged like a security fix when `AUTO_MERGE_UPGRADES` is `true`). If any stage fails, no PR
   is opened, the failing stage and `benchstat` table are written to the job summary, and the
   outputs are saved as the `go-upgrade-report` artifact.

A missing stage never passes silently on a routine bump. Until the fail-closed (#35) and benchmark
(#39) suites exist, only dry runs of the routine bump can succeed: the Monday run is always a dry
run, and a manual run with `dry_run=false` fails at the first missing stage. The stage table marks
each missing stage `PENDING`. When those issues merge, change the routine mode in `go-upgrade.yml`
(step "Resolve dry-run mode") and the `dry_run` input default. Security fixes are the exception
described above because waiting for those suites would leave the gate red.

To force or dry-run a candidate manually, run the **Go upgrade** workflow via `workflow_dispatch`
with `go_version` (e.g. `1.27.4`) and `dry_run` (`true` by default). `dry_run=false` is accepted only
when run on `dev`. A manual run without `go_version` scans first and falls back to the routine
discovery.

### Where the schedule runs

GitHub runs a cron from the workflow file on the **default branch** (`main`), while this repository
integrates on `dev`. The workflow therefore checks out and targets `dev` explicitly on a schedule, but
the file that decides what to do is `main`'s copy. Until a stable release fast-forwards `main` to a
`dev` that has this version of `go-upgrade.yml`, the cron runs the older file; a manual run on `dev`
uses the new one. After the release nothing needs to be done.

### One-time setup for the PR step

Opening the PR needs the weft GitHub App ([GitHub App](#github-app)): the repository variable
`WEFT_APP_CLIENT_ID` and the secret `WEFT_APP_PRIVATE_KEY`. The `open-pr` job mints a token with
**Contents**, **Pull requests** and **Workflows** write. The default `GITHUB_TOKEN` cannot be used,
because GitHub refuses any push that changes `.github/workflows/*` and this bump rewrites the
`go-version` lines. A run with `dry_run=false` and no App configured fails immediately with that
message. As a bonus, a PR opened with the App token triggers `ci.yml` like any other PR, so a
required CI check can report on it.

### Turning on auto-merge

The PR step always opens the PR. To let it merge itself, two things have to be on (both are the
owner's to change; the workflow only reads them):

1. Repository settings, General, Pull Requests: tick **Allow auto-merge**.
   (`gh api -X PATCH repos/omarmaarouf18/weft -F allow_auto_merge=true`)
2. Repository variable `AUTO_MERGE_UPGRADES` = `true`.
   (`gh variable set AUTO_MERGE_UPGRADES --body true`)

The workflow then runs `gh pr merge --auto --merge`. Auto-merge waits for the required checks of the
`dev` ruleset, so a red gate or red stack test blocks it. If the setting is off the step only warns.
Merging to `dev` also triggers the beta publish when `BETA_PUBLISH` is `true`; that is the same path
every merged PR takes. To stop the automatic merges, delete the variable (or set it to anything but
`true`); the PRs keep being opened.

### Tests

`scripts/go-upgrade_test.sh` runs as a gate stage. It covers discovery (14-day rule, missing dates,
rc versions, network errors), `plan` (security fix first, no age wait for it, routine only when
asked), `apply` (library `go` directives untouched), `bench-compare`
(threshold, noise, package names), `vuln-fix.sh` (stub govulncheck: reachable only, highest Go fix,
failure never reads as clean; fake `go` for `apply-deps`), `run --security-fix` and `run` stopping at
each failing stage with a stub gate and a
fake `go`. It needs `benchstat`; offline without it, those tests print `SKIPPED` locally and fail in
CI.

## Bumping a tool

Edit `tools/versions.env` (pin rule: a release at least 14 days old) for `GOSEC_VERSION`,
`GOSEC_XTOOLS_VERSION`, `GOVULNCHECK_VERSION`, `GITLEAKS_VERSION`, `BENCHSTAT_VERSION`, or `APIDIFF_VERSION`. Go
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
