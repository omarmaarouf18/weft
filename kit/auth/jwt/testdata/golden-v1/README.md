Files written by weft v1.0. `golden_test.go` checks that this version still reads them and still
writes the same layout. Never regenerate or edit them: a v1.x release must read everything v1.0
wrote (docs/COMPATIBILITY.md). The signing key is an obviously fake test key (seed bytes 0 to 31);
it signs nothing outside these tests.

- `signing_keys.txt`, `public_keys.txt`: `JWT_SIGNING_KEYS` and `JWT_PUBLIC_KEYS` values.
- `jwks.json`: the JWKS document for that key.
- `token_header.json`, `token_payload.json`, `token_signature.txt`: an access token issued at
  2026-12-13 12:00:10 UTC, kept as its header and payload exactly as signed and its signature (the
  test joins them back into the token).
- `revocation_markers.json`: the store markers written by `RevokeToken`, `RevokeSession` and
  `RevokeAllUserTokens` for that token, with the store generation started at 12:00:00 UTC.
