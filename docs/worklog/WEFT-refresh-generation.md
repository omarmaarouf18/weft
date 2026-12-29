# WEFT-refresh-generation: a refresh token ends with the store generation

## Changed
- `services/auth/auth.go`: `POST /auth/refresh` compares the issue time of the refresh token with
  `jwt:store_generation`, as every access token already is. Before, it asked only about the session, so a token
  whose record survived (a restored snapshot, or an operator who deleted the marker to sign everyone out as
  `docs/OPERATIONS.md` says) still got a new, valid access token, also for a user whose revocation was lost.
- `services/auth/session_test.go`: `TestRefreshEndsWithTheStoreGeneration`.
- `docs/SECURITY.md`, `docs/COMPATIBILITY.md`, ADR 0011: the marker covers refresh tokens too.

## Decisions
- Fixed in the auth service. `jwt.CheckRevocation` keeps its documented rule that claims without an issue time
  skip the age test; auth now passes the time.
- Refused with 401 and without a `refresh_token_reuse` event: nobody misused the token.

## Questions for the owner
- The branch `agent/WEFT-52-state-guide` describes this behaviour, and the extra step (delete `auth:refresh:*`)
  for a build without it. The two can be merged in either order. (work stopped here? no)
- The first start of auth on a store without the marker signs out refresh tokens too, not only access tokens.
  That is what `docs/SECURITY.md` promises; deployments upgraded from before ADR 0011 will notice it.
  (work stopped here? no)
- For CHANGELOG: Security: deleting or losing the revocation store's generation marker now also ends refresh tokens.

## Verification (literal output)
`make check` passes (it is what lets this be committed). Without the change in `auth.go` the new test fails:
`refresh with a token from before the reset: 200, want 401`.

## Not verified
- Not run against a real Redis with a restored snapshot.
