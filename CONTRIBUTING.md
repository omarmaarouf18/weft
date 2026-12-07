# Contributing

AI coding agents: read [AGENTS.md](AGENTS.md) first.

## Setup

You need Go (version in `tools/versions.env`), `jq`, and Docker for the local stack.

```sh
make setup        # use .githooks
make up           # local stack on :8080
bash scripts/smoke.sh
```

## Before you commit

```sh
make check                                   # the full gate; stamps the tree
make commit FILES="kit/bus/memory.go kit/bus/bustest/bustest.go" MSG="fix(kit): ..."
```

`make check` runs formatting, version drift, go.mod tidiness, build, vet, race tests, a generator
smoke test, gosec, govulncheck, gitleaks, actionlint and compose validation. CI runs the same scripts.

## Rules

- [Conventional Commits](https://www.conventionalcommits.org/): `feat`, `fix`, `refactor`, `docs`, `test`,
  `build`, `ci`, `chore`; scope is the task ID or the package.
- Behaviour changes come with tests; bug fixes with a regression test.
- Exported kit API changes need a CHANGELOG entry. What may change and what may not is set by the
  [compatibility policy](docs/COMPATIBILITY.md): before v1.0.0 breaking ones go under "Breaking";
  from v1.0.0 nothing the policy covers breaks in a v1.x release.
- Significant choices get an ADR in [docs/adr/](docs/adr/).
- Never commit secrets, `.env` files, keys or certificates.
