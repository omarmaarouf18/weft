# AI Context: weft

Current state for an agent starting work today. Keep it short; history goes to CHANGELOG.md.

## State (2026-12-29)

- **Heading for v1.0.0; nothing is tagged yet**, not even a candidate or a beta. The scope is closed
  (`docs/ARCHITECTURE.md`, "After 1.0") and CI fails a Go API break (`make api-check`).
- **Work lands on `dev`** through a pull request. `main`, GitHub's default branch, moves only at a
  stable release and is far behind, so branch from `dev`.
- **kit and drivers:** the `kit` module imports no database, broker, gRPC or OpenTelemetry client.
  Drivers are `redis`, `mongo`, `otlp` and `grpc`. Access tokens are Ed25519 and services identify
  each other by mTLS certificate.
- **Ready services:** gateway, auth (email + SMS one-time codes, refresh rotation with reuse detection,
  per-address lockout), notification (inbox, live WebSocket push, bus input). Both admit on their internal
  routes only the services named in `INTERNAL_CALLERS`.
- **CLI:** `weft new service` (routes, Mongo store, events, a passing test, compose and gateway
  wiring), `weft keys`, `weft secret`, `weft dlq`.
- **saas-core ports** (`ports/`, reports in `docs/ports/`): chat, notification, gateway, auth and user.
  All five together pass saas-core's e2e suite on its staging stack. Only saas-chat runs in
  production: image `sha-02299f5` (commit `02299f5`, with staff levels, ticket transfer and custom roles)
  since 2026-12-28. The other four lack the later saas-core changes (PR #194).
- **Repo plumbing:** gate (`make check`), stamps, `make commit`, hooks; CI (Gate, Stack smoke test,
  API compatibility, Go floor, MongoDB 6 to 9, OpenTelemetry collector, fuzzing, CodeQL); clean-room consumer test; `dev` beta and `main` stable release
  channels with images on GHCR.

## Next: the v1.0.0 release

The go/no-go list is in `docs/WORKFLOW.md` ("Go/no-go for v1.0.0") and the tracker is #5. The open
P0 issues (#5, #26, #30, #40) are the ones only the candidate or the release can close. An issue whose work
is on `dev` can still show as open, because GitHub closes it only when the work reaches `main`: #15, #22, #33,
#44, #52 and #55 are done on `dev`.

1. Cut `v1.0.0-rc.1` with the Release Stable workflow. Its last run (2026-12-22) stopped at the
   GitHub App credentials check (`docs/CI_CD_AND_HOOKS.md`, "GitHub App").
2. Bake it for 14 days in one of the owner's projects and record the saas-chat production run on it
   (#40).
3. The owner decides on an external security review (#47) and ships or defers each open issue
   labelled `P1: should ship in v1.0`.
4. The owner also wants one passed outside trial before v1.0.0 (decided 2026-12-23; PR #173 writes
   the process).

## Known gaps

| Gap | Tracked |
|---|---|
| No Kubernetes manifests or drain test | #48 |
| No Grafana dashboard or Prometheus alert rules | #50 |
| The bus creates no trace spans of its own, only carries the context | question in `docs/worklog/WEFT-33.md` |
| No protobuf codegen in weft, no Flutter client package | after 1.0 |
| No PostgreSQL, NATS or Kafka drivers | after 1.0 |

## Workflow

Branches, commits, the gate and reports: `AGENTS.md` and `docs/WORKFLOW.md`.
