# Changelog

All notable changes. Versions are tags `vX.Y.Z` (repository) and `kit/vX.Y.Z` (Go module).
`make release` refuses a version without a section here.

## Unreleased

### kit
- `kv`: `SetNX` claims a key only if it is absent, atomically (idempotency keys, in-flight locks).
  It is the optional `kv.SetNXer` interface, so existing stores stay valid; `kv.Memory` and the
  Redis driver's `KV` (`SET NX PX`) implement it, `kvtest` checks it, and `kv.SetNX` returns
  `kv.ErrNoSetNX` for a store without it.

## v0.1.0

First release, extracted from saas-core and elmetr-academy.

### kit
- `service`: one-call bootstrap (`service.Main`) with logging, request ids, panic recovery, security
  headers, body limits, read timeouts, `/healthz` `/readyz` `/metrics`, graceful drain, `-check-env`
  and `-healthcheck`; options `RequireMongo`, `RequireRedis`, `BehindGateway`, `PublicListener`.
- `auth/jwt`: instance-based HS256 manager merging both projects: tenant id, sessions, client, AMR,
  revocation by token, session or user, fail-closed lookups with one blip retry.
- `auth`: `GatewayOnly`, `InternalOnly`, `RequireUser` (roles, optional query token).
- `bus`: Redis Streams consumer groups with retries, dead letters, crash recovery and trace
  propagation; in-memory twin for dev.
- `svcclient`, `grpcx`, `ws`, `obs`, `config`, `logx`, `mongox`, `redisx`, `tlsx` policy: new.
- `httpx`, `ratelimit`, `resilience`, `storage`, `redact`, `passwordpolicy`, `textguard`, `secrets`,
  `testutil`: carried over; the security-event auditor no longer depends on AWS.

### services
- `gateway`, `auth`, `notification`: see README.

### tooling
- `weft new service`, the gate, hooks, CI, images, releases.
