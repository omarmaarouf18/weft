# AGENTS.md — rules for AI coding agents

> The only instruction file for AI agents in this repo. Do not add per-tool copies (`CLAUDE.md`,
> `GEMINI.md`, `.cursorrules`, ...).
> Humans: this is also the fastest onboarding read.

## 1. What this project is

**weft** is a Go framework for microservices: one tested, stack-neutral core that every service
shares, with infrastructure plugged in through drivers.

- `kit/` — the framework (one Go module): service bootstrap, config, capability interfaces with
  in-memory implementations (bus, kv, pubsub, ratelimit), JWT, auth middleware, service client,
  WebSockets, observability, resilience, TLS policy, storage. It imports no database, cache or broker
  client, gRPC or OpenTelemetry.
- `drivers/<name>/` — one Go module per backend (`redis`, `mongo`, `otlp`, `grpc`), implementing the kit's interfaces.
- `services/` — ready services run as they are: `gateway`, `auth`, `notification` (one Go module).
- `examples/orders` — a complete example service.
- `tools/weft` — the generator (`make new-service NAME=x`).
- Owner: Omar. Repository `omarmaarouf18/weft`.

## 2. Read before you code

| Doc | When |
|---|---|
| `AI_CONTEXT.md` | **First, every session.** Current state and next task |
| `docs/ARCHITECTURE.md` | Any change that crosses a package or a service |
| `docs/SECURITY.md` | Any change to auth, TLS, the gateway, secrets, or error handling |
| `docs/METHODOLOGY.md` | Which stage your work is in, what ends it, who decides; the level of each package |
| `docs/WORKFLOW.md` | Branches, commits, the gate, reports |
| `docs/COMPATIBILITY.md` | Any change to something a consumer depends on (exported API, env vars, HTTP, events, tokens, stored data, metrics) |
| `docs/CI_CD_AND_HOOKS.md` | Changing scripts, hooks, workflows or tool versions |
| `docs/adr/` | Before proposing a design change: check whether it is already decided |

If a doc and the code disagree, **stop and ask** rather than guessing which one is right.

## 3. Golden rules (non-negotiable)

### 3.1 Security
1. **Production is the default.** Only `APP_ENV=local|test` relaxes anything. Never add a relaxation
   that is not gated on `config.Env.Dev()`.
2. **Fail closed.** If a store or another check cannot run, deny the request (token revocation, rate
   limits, lockouts). Never "skip the check when the store is down".
3. **mTLS between services outside dev** on every listener and outbound call (`tlsx.ServerConfig`,
   `tlsx.ClientConfig`). Only the gateway's public listener is exempt (`service.PublicListener`).
4. **Callers are identified by their mTLS certificate** (ADR 0007): internal routes use
   `s.ServicesOnly(...)` with the narrowest allow list, public routes accept only the gateway's
   certificate (`BehindGateway`). `/internal/` routes are never reachable through the gateway. The
   shared `X-Gateway-Secret` / `X-Internal-Token` headers are removed (ADR 0010); only in dev do
   `ServicesOnly` and `BehindGateway` let callers without a certificate through.
5. **Only the token issuer holds a signing key** (ADR 0006). Services verify with public keys
   (`s.TokenVerifier()`); never add a shared signing secret (the HS256 mode is removed, ADR 0010).
6. **Errors to clients are sanitized** with `httpx.WriteSafeError`. No backend error text, stack, query
   or secret reaches a response or a log line unredacted.
7. **Secrets never appear** in errors, logs, tests' fixtures that look real, or commits. Test secrets are
   obviously fake (`0123456789abcdef...`).

### 3.2 Code
8. Library code in `kit/` is instance-based: no package-level mutable state, no `init()` side effects,
   no reading `os.Getenv` outside `config` and `service`.
9. Every exported identifier has a doc comment that says **why** and gives units, defaults and failure
   behaviour.
10. New dependencies need a sentence of justification in the commit message and a row in
    `docs/DEPENDENCIES.md`; prefer the standard library. Direct dependencies of `kit` and the drivers
    are pinned to tagged releases; an untagged pseudo-version needs a written reason there.
11. Every behaviour change has a test. Bugs get a regression test that fails before the fix.
12. Bus handlers are idempotent; HTTP handlers check ownership and answer 404 (not 403) for other
    users' resources.
13. `services/*` and `examples/*` use the kit; they never copy kit code.
14. `kit` never imports an infrastructure client (database, cache, broker): it declares a capability
    interface and drivers implement it (ADR 0005). Every implementation, memory included, passes the
    capability's conformance suite (`bustest`, `kvtest`, `pubsubtest`, `ratelimittest`).

### 3.3 Compatibility
15. `kit` and every driver are versioned together (`kit/vX.Y.Z`, `drivers/<name>/vX.Y.Z`).
    [`docs/COMPATIBILITY.md`](docs/COMPATIBILITY.md) is the rulebook. Before v1.0.0, breaking an
    exported API needs a minor bump and a CHANGELOG entry under "Breaking". From v1.0.0, nothing it
    covers (Go API, environment variables, HTTP APIs, events, token claims, persisted data, file
    formats, metrics, log fields) breaks in v1.x: a break is a new major version, and removing
    something needs a `Deprecated:` notice in an earlier minor release. If a change might be
    breaking, stop and ask. CI blocks a Go API break (`API compatibility`, `make api-check`); an
    entry in `.github/api-breaks.allow` is the owner's decision, never an agent's.

## 4. Repo map

```
kit/            the framework module (see README package table)
drivers/        one module per backend: redis, mongo, otlp, grpc
services/       gateway, auth, notification (one module, package main each)
examples/       orders: complete reference service
ports/          existing services rebuilt on weft (saas-chat, saas-notification, saas-gateway, saas-auth, saas-user), with reports in docs/ports/
tools/weft/     generator + templates
deploy/         docker-compose for the local stack, .env.example
scripts/        gate, stamps, commit, release, tool install, smoke test
tools/versions.env   pinned Go and gate tool versions
.githooks/      pre-commit (stamp), pre-push (branch rules + gate)
.github/        CI, images, release, dependabot
docs/           getting-started, ARCHITECTURE, drivers, configuration, SECURITY, OPERATIONS,
                WORKFLOW, CI_CD_AND_HOOKS, adr/, worklog/
```

## 5. Build, run, gate

- Toolchain: Go per `tools/versions.env` (`GO_VERSION`).
- Iterate: `go test ./kit/<pkg>/...` on what you touched.
- **The gate, before every commit:** `make check` (versions, gofmt, tidy, build, vet, race tests,
  generator smoke, gosec, govulncheck, gitleaks, actionlint, compose). It stamps the exact tree.
- **Commit only with** `make commit FILES="..." MSG="..."`. Raw `git commit` is refused without a stamp.
- Local stack: `make up`, then `bash scripts/smoke.sh`.

## 6. How agents work here (details: `docs/WORKFLOW.md`)

- **Session start:** read `AI_CONTEXT.md`; `git status --short` must be clean or hold only your work.
- **Work only on your branch** `agent/<TASK-ID>-<slug>` in your worktree (`make worktree-new`). Never
  push, merge, rebase, force-push, or use `--no-verify`. The owner merges into `dev` and pushes.
- **Do not edit** `AI_CONTEXT.md` or `CHANGELOG.md` on an agent branch; write `docs/worklog/<TASK-ID>.md`.
- **Commits:** Conventional Commits with the task ID as scope: `feat(WEFT-12): bus metrics`. One logical
  change per commit.
- **Stop and ask when** a decision is not covered by the task or an ADR, a change would weaken a rule in
  section 3, a gate fails and you cannot fix it in scope, or you want to change an exported kit API.
- **Report** with literal command output, never reconstructed. Anything not run is listed as unverified.
- **Language:** English for code, comments, commits and docs.
