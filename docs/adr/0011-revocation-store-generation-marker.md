# 0011: A generation marker makes the revocation store fail closed when it loses data

- Status: accepted
- Date: 2026-12-11

## Context
Revoked tokens are remembered as markers in the shared `kv.Store` (the token id, the session, and a
per-user "invalidated before" time). A marker lives until the token could no longer be refreshed.
If the store loses its data (a `FLUSHALL`, a failover to an empty or lagging replica, a restore of an
old snapshot, an eviction), the markers are gone, and a token that was revoked verifies again until
it expires, up to 24 hours plus the 7-day refresh window. Absence of a marker was read as "not
revoked", although the store could no longer say. Issue #46 (plan item E6) asked what should happen.

The options were: (a) detect the loss with a key that is never written by anything else and, when it
is missing, reject everything issued before that moment; (b) keep a durable per-user
`tokens_valid_after` in the auth service's database; (c) accept the risk and rely on short token
lifetimes.

## Decision
Option (a), in `kit/auth/jwt`, with no change to the token format.

- The store holds one marker, `jwt:store_generation`, without a lifetime. Its value is a unix second:
  tokens issued at or before it are rejected (`ErrTokenRevoked` wrapping `ErrStoreReset`).
- If the marker is missing (brand-new store, or data lost), the manager starts a new generation: it
  takes the current second as the floor, waits until that second has ended (tokens and markers have
  one-second resolution, so a token of the same second cannot be ordered against it), and then writes
  the marker. Until it is written, the checking request waits, so nothing is accepted in between.
  Users sign in again. An unreadable marker is treated as missing.
- Any manager does this, issuer or verifier. The issue suggested only the issuer should re-seed; but a
  verifier already writes revocation markers to the same store, and waiting for a login to repair
  the store would turn a flush into an outage for everyone already signed in. Concurrent starts, in
  one process or several, are harmless: whoever finds the marker written adopts it.
- `Issue` ensures the marker before it signs (and fails if the store is unreachable), so a token is
  never issued into a store whose history is unknown, and it never issues a token that the marker it
  just wrote would reject.
- Every check reads the marker together with the other revocation markers, in one store request
  when the store implements the optional `kv.BatchGetter` (the Redis driver: one `MGET`); the first
  version of this decision read it first, as a separate request. A store that cannot be read still
  fails closed (503), as before.
- `Dev` managers skip it: a dev store is in-process and starts empty at every restart, which would
  sign everyone out each time.

Option (b) needs a database round trip or a replicated cache in every verifier, which is the cost the
store exists to avoid. Option (c) was the behaviour before.

## Consequences
- A flushed store costs a sign-in for everyone, not a security hole. Fresh deployments and the first
  start after upgrading to a release with this marker also start a generation (the first token
  check or sign-in waits up to a second once).
- It detects loss of the whole dataset, or of the marker. It cannot detect loss of individual
  markers while the generation marker survives: an eviction policy that removes keys under memory
  pressure, or a failover to a replica that lags behind. Operators must run the store with
  persistence and `maxmemory-policy noeviction` (see OPERATIONS.md). This is stated in SECURITY.md.
- Refresh tokens are not JWTs, so `services/auth` has to pass their issue time to `CheckRevocation`. It
  first did not, and a refresh token whose record survived the loss of the marker still worked; fixed in
  WEFT-refresh-generation.
- New key family `jwt:store_generation` (additive, [COMPATIBILITY 2.6](../COMPATIBILITY.md)); new
  exported `jwt.ErrStoreReset`. Tokens, claims and the other keys are unchanged.
