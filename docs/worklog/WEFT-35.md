# WEFT-35: failure tests for fail-closed behaviour

Issue #35 (plan item D5).

## Changed

Tests only, plus the Makefile target and docs that point at them. No library or service code changed:
none of the tests found a bug.

- `drivers/redis/outage_test.go`, `faultproxy_test.go`: Redis killed under a token verifier
  (`RequireUser`), the rate limiters, a service's readiness probes, a Streams consumer and a Pub/Sub
  subscription. Each scenario runs on miniredis and, with `TEST_REDIS_URI`, on a real Redis.
- `drivers/mongo/outage_test.go`: MongoDB killed under a service: readiness, reads and writes, recovery
  with the same client.
- `services/gateway/outage_test.go`: the real gateway on the real Redis driver, Redis killed: 429, no
  request reaches the backend, then it serves again.
- `kit/auth/issuer_outage_test.go`: the token issuer's JWKS endpoint killed and restarted (a real
  listener, not a canned 503) under a verifier that is never rebuilt, including a key rotation while it
  was down.
- `Makefile`: `make outage-test`. `docs/OPERATIONS.md`: "Outage drills" (row-by-row table of what proves
  what, and how to run it). `docs/SECURITY.md`: one paragraph under the fail-closed table.
  `.github/workflows/ci.yml`: a comment only (the existing `TEST_*` variables already run these).

## Decisions

- **How an outage is staged.** A small TCP proxy (`faultProxy`) sits between the client and the server.
  Killing it closes every connection and refuses new ones; starting it again listens on the same
  address. That is what a client sees when the server process dies and comes back, on the real Redis and
  MongoDB too, and it needs nothing from the CI service containers (which cannot be stopped from a test).
  A server that restarts empty is a different failure, handled by the generation marker of PR #86; a
  server that stalls without closing connections is `TestRealStalledServerFailsLimitsWithError`.
- **The helper is copied, not shared.** `faultproxy_test.go` exists in `drivers/redis`, `drivers/mongo`
  and `services/gateway` because modules cannot share test code without exporting it from `kit`, and a
  new exported package is an API decision this issue does not ask for.
- **At least once, not exactly once.** The consumer test asserts that every message is seen at least
  once, because a message being handled when Redis dies is redelivered after its acknowledgement fails.
- **The compose scenario is not scripted.** The issue allows "a scripted scenario in CI or a documented
  make target". The Go tests run in CI against real Redis and MongoDB, which covers that; a drill with
  `docker compose stop redis` against the full stack would add the gateway-to-auth path and is left as a
  manual step, written in OPERATIONS.md.

## Proof that the tests can fail

Each of these was applied by hand, the named test failed on both miniredis and real Redis, and the
change was then reverted:

- `jwt.lookup` returns `nil` instead of an error when the store is unreachable: the revocation test
  fails (`valid token with Redis down: 200, want 503`).
- `ratelimit` store errors allow instead of deny: the rate limit test fails
  (`limited=false retry=0s`) and so does the gateway test (`with Redis down: 200, want 429`).

## Not verified

- A compose-stack run (`make up`, `docker compose stop redis`).
- Redis Sentinel and cluster failover.
- Behaviour on PR #86's branch is checked in the PR description.
