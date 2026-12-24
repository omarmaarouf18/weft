# WEFT-refresh-marker: a refresh leaves nothing in the store

From the performance audit of `dev` @ 801087a. Branch `claude/refresh-marker`, on top of
`claude/service-trust`, which changes the same code.

## Changed

- `services/auth`: a refresh token now carries its session id, issue time and expiry, signed with a key
  derived from `OTP_KEY` (purpose `refresh-token`). A used token is recognised by that signature and by
  having no stored record. Before, every refresh wrote an `auth:refresh-used:<hash>` key that stayed for
  `REFRESH_TTL`: about 245 bytes of Redis memory, 30 days, for each refresh of each user.
- `services/auth`: refusing a refresh because the user is gone or signed out everywhere no longer deletes
  the token's record. A token without a record counts as used; the record expires by itself.

## Decisions

- What makes a token work did not change: 32 random bytes, found by their SHA-256 hash, and a record
  signed with its own key.
- Tokens issued before this change keep working, and their use still writes the mark, so the reuse of
  one still ends its session. The marks disappear one `REFRESH_TTL` after the deploy.
- The expiry is in the token, not computed from `REFRESH_TTL`, so raising `REFRESH_TTL` does not make
  tokens that had expired look reused.
- A used token of a session that has already ended answers 401 without another `refresh_token_reuse`
  event. Otherwise a client that retries after signing out would be reported as theft.
- While old and new instances run side by side (and after a rollback), an old instance refuses the reuse
  of a token that a new one consumed, but does not end the session for it.
- `testdata/formats.json` gains one entry; the existing ones are unchanged.
- A refresh token is now about 180 characters long, before 64. Clients that store it in a column of a
  fixed size need to check it.

## Verification

- `make check` on the exact tree, with a real MongoDB 7 and a real Redis.
- `TestRefreshLeavesNothingBehind`, `TestUnsignedRefreshTokens`, `TestOnlyAUsedTokenEndsTheSession`,
  `TestEndedSessionsAreNotReportedAsReuse`, and the existing session and outage tests.

## CHANGELOG text (for the owner to fold in)

- `auth`: refreshing no longer stores a mark of each used refresh token for 30 days. Refresh tokens are
  longer (about 180 characters).
