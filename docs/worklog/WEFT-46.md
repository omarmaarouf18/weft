# WEFT-46: revocation store fails closed when it loses its data (issue #46, plan E6)

## Changed
- `kit/auth/jwt/jwt.go`: a generation marker (`jwt:store_generation`, unix second, no lifetime) in the
  revocation store. `CheckRevocation` reads it first and rejects tokens issued at or before it
  (`ErrTokenRevoked` wrapping the new `ErrStoreReset`). A missing or unreadable marker starts a new
  generation: floor = current second, wait for the second to end, write the marker (mutex in the
  process; other processes adopt whatever is written). `Issue` ensures the marker before signing and
  fails if the store is unreachable. Dev managers skip all of it.
- `kit/auth/jwt/generation_test.go`: flushed store (revoke, flush, old token refused, new sign-in works
  and can be revoked), same-second token, issuer and verifier agreeing, store outage, malformed
  marker, bare session claims (refresh path), dev skip, concurrent verifies (race).
- `drivers/redis/revocation_test.go`, `real_redis_test.go`: the same scenario on miniredis and on a real
  Redis (`TestRealRevocationSurvivesFlush`, CI's `TEST_REDIS_URI`), issuer and verifier as two
  managers on one database.
- Docs: ADR 0011, SECURITY.md (fail-closed table and "Revocation store"), OPERATIONS.md checklist,
  drivers.md, COMPATIBILITY 2.6 (new key), UPGRADING step 7.5.

## Decisions
- Option (a) of the issue, without the "only the issuer re-seeds" part: any manager starts the new
  generation, because waiting for a login would make a flush an outage for everyone signed in
  (ADR 0011).
- No token or claim change (issue non-goal). Existing tokens keep working until the store is
  actually found without its marker.
- `Issue` failing when the store is unreachable is new; login already needs the store (refresh tokens,
  rate limits), and a token signed during an outage could be caught by a later floor anyway.
- Dev skips it, otherwise every restart of a dev service with an in-process store signs everyone out.

## Questions for the owner
- None blocking. For CHANGELOG (not edited here, see AGENTS.md): Added `jwt.ErrStoreReset`; Fixed:
  revoked tokens became valid again after the revocation store lost its data; Changed: one extra store
  read per token verification, `jwt.Manager.Issue` needs the store, first check on a new store waits up
  to one second.

## Not verified
- Redis maxmemory eviction and replica lag: documented as out of reach, not tested.
