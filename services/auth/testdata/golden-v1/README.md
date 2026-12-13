Data written by the auth service of weft v1.0. `golden_test.go` checks that this version still reads
it and still writes the same layout. Never regenerate or edit these files: a v1.x release must read
everything v1.0 wrote (docs/COMPATIBILITY.md). The `OTP_KEY` is a test-only value.

- `store.json`: the shared-store keys and values for a one-time code (HMAC of
  `channel NUL destination NUL code` under a key derived from `OTP_KEY`) and for a refresh token
  (stored under the SHA-256 of the token; `refresh_used_key` marks it consumed), with the inputs
  that produced them.
- `user.extjson`: a user document as stored in MongoDB (canonical Extended JSON).
