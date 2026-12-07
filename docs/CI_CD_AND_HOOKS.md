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
| `ci.yml` | push to dev/main, pull requests | gate, pushed-range secret scan, stack smoke test |
| `images.yml` | push to main, `v*` tags | build and push `ghcr.io/<owner>/weft-<service>` with provenance |
| `release.yml` | `v*` tags | GitHub release with that version's CHANGELOG section |
| `dependabot.yml` | weekly | Go modules, Actions and base images, grouped, targeting `dev` |

Actions are pinned to full commit SHAs with the version in a comment; dependabot keeps them current.

## Hooks

`make setup` (run by every make target that commits or pushes) sets `core.hooksPath=.githooks`.

- `pre-commit`: refuses a commit whose tree has no passing stamp (merges and reverts are exempt; they
  are covered by the pre-push gate and CI).
- `pre-push`: refuses pushes from worktrees and `agent/*` branches, refuses updates of `main` outside
  `make release`, skips the gate for delete-only pushes, and otherwise runs the gate unless the exact
  working tree already has a stamp.

## Updating dependencies

`bash scripts/update-deps.sh` (needs network) upgrades every module with `go get -u`, applies the
pins it documents, tidies, and runs the version guard. Then `make check` and commit the go.mod and
go.sum changes. Dependabot opens the same updates weekly as pull requests.

## Bumping a tool

Edit `tools/versions.env` (pin rule: a release at least 14 days old). For `GO_VERSION`, also update the
lines `scripts/check-versions.sh` then reports (go.mod files, workflows, Dockerfile).
