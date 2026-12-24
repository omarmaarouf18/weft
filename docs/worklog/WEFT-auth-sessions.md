# WEFT-auth-sessions: revocations last, refresh survives an outage, a role change reports failure

Branch `claude/project-thread-vhzxqc`, from `dev` @ 801087a.

## Changed

- `kit/auth/jwt`: new optional `Options.SessionTTL`. Session and user revocation markers live that long
  when it is longer than the default (8 days, unchanged). Additive; the API check lists it as added.
- `services/auth`: passes `REFRESH_TTL` plus one hour, so a revoked session stays revoked for as long as a
  refresh token of it can exist.
- `services/auth` `POST /auth/refresh`: the refresh token is consumed last. The user, the revocation
  checks, the new token and the used mark come first; if any of them cannot be read or written the
  answer is 503 and the same token works afterwards. 401 is only for an unknown, consumed or revoked token or
  a user that does not exist. Before, a failed read answered 401 with the token already spent.
- The same handler: when a consumed token is reused and its session cannot be revoked, the answer is
  503 (was 401) and the audit event says `session not revoked`.
- `services/auth` `POST /internal/users/{id}/role`: 503 when existing tokens cannot be revoked (was
  204). Retrying is safe. `role_changed` is audited as soon as the role is stored.
- Tests: `kit/auth/jwt/session_ttl_test.go`, `services/auth/session_test.go`.

## Decisions

- The used mark is written before the token is consumed, so a failure in between cannot hide a later
  reuse. Side effect: of two parallel refreshes with one token, the loser now always revokes the
  session. Before, that depended on which request reached the store first.
- `SessionTTL` covers user revocations too, so an issuer built on `CheckRevocation` gets the same
  guarantee for both.

## CHANGELOG text (for the owner to fold in)

- auth: a revoked session is remembered for longer than `REFRESH_TTL` (was 8 days). New
  `jwt.Options.SessionTTL` for issuers with refresh tokens of their own.
- auth: `/auth/refresh` answers 503 and does not consume the token when a store is unreachable (was
  401). `/internal/users/{id}/role` answers 503 when existing tokens cannot be revoked (was 204).

## Questions for the owner

- A grace period for a refresh whose response was lost is not part of this change (work stopped: no).

## Not verified

- Redis and MongoDB outages with the real servers: the tests use an in-memory store that is made to fail.
