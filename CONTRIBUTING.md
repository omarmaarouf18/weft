# Contributing

AI coding agents: read [AGENTS.md](AGENTS.md) first.

## Setup

You need Go (version in `tools/versions.env`), `jq`, and Docker for the local stack.

```sh
make setup        # use .githooks
make up           # local stack on :8080
bash scripts/smoke.sh
```

## Reporting a problem

Not a contributor, just hit a bug? [docs/SUPPORT.md](docs/SUPPORT.md) says where to report it and what happens
next. The path a change takes from an idea to a supported release is [docs/METHODOLOGY.md](docs/METHODOLOGY.md).

## Before you commit

```sh
make check                                   # the full gate; stamps the tree
make commit FILES="kit/bus/memory.go kit/bus/bustest/bustest.go" MSG="fix(kit): ..."
```

`make check` runs formatting, version drift, go.mod tidiness, build, vet, race tests, a generator
smoke test, gosec, govulncheck, gitleaks, actionlint and compose validation. CI runs the same scripts.

## Branch protection and PR flow

The `dev` and `main` branches are protected by GitHub rulesets:

- **dev**: All changes must come via pull request. PRs require the `Gate` and `Stack smoke test`
  checks to pass. No force pushes or deletions.
- **main**: Updated only by the `release-stable.yml` workflow (manual trigger with version input).
  No direct pushes, force pushes, or deletions.

To contribute:

1. Create your branch from `dev` (or from an agent worktree).
2. Make changes, run `make check`, `make commit`.
3. Open a PR targeting `dev`. The PR template will be filled automatically.
4. Wait for CI (Gate + Stack smoke test) to pass.
5. Owner merges the PR (merge commit style).
6. Pull `dev` locally: `git checkout dev && git pull origin dev`.

## Rules

- [Conventional Commits](https://www.conventionalcommits.org/): `feat`, `fix`, `refactor`, `docs`, `test`,
  `build`, `ci`, `chore`; scope is the task ID or the package.
- Behaviour changes come with tests; bug fixes with a regression test.
- Exported kit API changes need a CHANGELOG entry. What may change and what may not is set by the
  [compatibility policy](docs/COMPATIBILITY.md): before v1.0.0 breaking ones go under "Breaking";
  from v1.0.0 nothing the policy covers breaks in a v1.x release. CI fails a pull request that
  breaks the exported Go API of `kit` or a driver (`make api-check` runs the same check); an
  intended break is listed in `.github/api-breaks.allow` (compatibility policy, section 7).
- Significant choices get an ADR in [docs/adr/](docs/adr/).
- Never commit secrets, `.env` files, keys or certificates.
