# WEFT-slow-dependencies: a slow issuer or database no longer slows healthy requests

From the performance audit of `dev` @ 801087a. Branch `claude/project-thread-4rmp2k`.

## Changed

- `kit/auth/jwt` (`RemoteKeys`, used with `JWT_JWKS_URL`): the key set is fetched outside the lock, one
  fetch at a time, independent of the request that started it. A request whose key is cached waits at
  most 250 ms for a refresh that is due, and not at all when the previous refresh failed. A request that
  needs a key nobody has yet waits for the running fetch. While no key was ever loaded, a failed fetch
  is retried after 1 s instead of `MinInterval` (30 s). It still fails closed: no key, no access.
- `kit/auth/jwt` (`ParseSigningKeys`, `ParsePublicKeys`): errors name a malformed item by its position
  and never repeat any part of it.
- `ports/saas-gateway` (`internal/version`): past `VERSION_CACHE_TTL` the version gate answers from the
  policy it has and reads MongoDB in the background, one read at a time, every 5 s while reads fail.
- `ports/saas-gateway` (`admin.go`): the admin routes read the policy from MongoDB, so a partial update
  cannot undo a change saved through another instance. With MongoDB unreachable it answers 503.

## Measured (audit load tests, 4 vCPU, loopback)

| Case | Before | After |
|---|---|---|
| 200 verifications/s, keys stale, issuer hangs | p50 555 ms, p99 4.9 s, max 5.0 s | p50 0.13 ms, p99 160 ms, max 251 ms, 0 errors |
| First request of a new process is cancelled | other requests refused for 30.1 s | none refused |
| 50 requests/s through the version gate, MongoDB hangs | 194 of 194 over 1 s, max 2.0 s | 0 of 194, max 0.05 ms |

## Decisions

- A stale key is not served immediately, as a plain stale-while-revalidate cache would: the first
  requests wait up to 250 ms. With an issuer that answers, a key removed from it still stops working
  at `MaxAge` (10 min), as `TestRunbookTokenSigningKeys` requires.
- No exported identifier of the kit changed; two durations are constants, not options.
- With `VERSION_CACHE_TTL=0` requests still wait for their own read, but only until one fails.

## CHANGELOG text (for the owner to fold in)

- `jwt`: a slow or unreachable issuer no longer delays requests whose key is cached, and a service that
  starts before its issuer verifies tokens within a second of the issuer answering.
- `jwt`: errors about `JWT_SIGNING_KEYS` and `JWT_PUBLIC_KEYS` name the malformed item by position.
