# Security model

Each threat at these boundaries, with its control and the test that proves it, is listed in the
[threat model](THREAT_MODEL.md).

## Trust boundaries

```
internet ──TLS (edge or PUBLIC_TLS_*)──▶ gateway ──mTLS──▶ services ──mTLS──▶ services
                                           │                  │
                              certificate "gateway"     certificate "<service>":
                              strips X-Internal-Token   checked per route (ServicesOnly)
```

| Boundary | Control | Where |
|---|---|---|
| Internet → gateway | TLS at the edge; per-IP rate limit; CORS allowlist; `/internal/`, encoded-slash and backslash paths refused; client `X-Forwarded-For` trusted only from `TRUSTED_PROXIES` and read from the right past them, and `X-Real-IP` set to the same address | `services/gateway` |
| Gateway → service | Mutual TLS; public routes accept only the certificate named `GATEWAY_IDENTITY` (`service.BehindGateway`) | `kit/service`, `kit/auth` |
| Service → service | Mutual TLS; internal routes name the services allowed to call (`s.ServicesOnly("billing")`), never the gateway; gRPC applies the same rule | `kit/auth`, `drivers/grpc/grpcx` |
| End user → data | Access token verified in each service with the issuer's public keys; ownership checked; other users' resources answer 404 | services |

**Identity is the certificate** (ADR 0007). Each service gets a certificate from the internal CA whose
first DNS SAN (or CN) is its name. No secret shared between services is needed outside dev: a
compromised service can call only the routes that name it, and cannot pass as the gateway. The shared
`X-Gateway-Secret` / `X-Internal-Token` headers are removed (ADR 0010); the gateway still strips them
from client requests for backends not on weft yet. Dev (`APP_ENV=local|test`) has no TLS, so there
`ServicesOnly` and `BehindGateway` let callers without a certificate through, unnamed; outside dev they
are refused. Built by hand, `auth.ServiceOptions` refuses them unless `AllowWithoutCertificate` is set.

## Production is the default

`APP_ENV=local` and `APP_ENV=test` are dev. Anything else, unset and typos included, is production,
where a service refuses to start with: plain or server-only TLS between services, weak or placeholder
secrets (fewer than 32 bytes), a token issuer without signing keys or a verifier without public keys,
a `Required` driver without its settings, plain-http token-key or trace endpoints, and log-only OTP
senders. Every problem is reported at once and no secret value is printed.

Any variable can be read from a file (`NAME_FILE`), the way Docker and Kubernetes mount secrets, so
secrets need not live in the process environment.

## Fail closed

| Check | When it cannot run |
|---|---|
| Token signature | keys unavailable (JWKS unreachable, nothing cached) → 503, and the fetch is retried at most once a second; cached keys keep working while the issuer is down or slow, and requests that use them do not wait for it |
| Token revocation (token, session, user) | store unreachable → request rejected (one 500 ms retry for a blip) |
| Token revocation, store emptied (flush, failover to an empty replica) | generation marker missing → every token issued up to that moment is rejected (401, sign in again); see "Revocation store" |
| Rate limits and lockouts | store unreachable or not configured → 429 |
| Service identity | no verified certificate outside dev → 401 |
| Readiness | `/readyz` fails, the load balancer drains the instance |

Limiters keyed by a client address count an IPv6 client by its /64 network, the least one customer gets, so
moving inside it does not give a new budget (`kit/ratelimit` `TestIPv6ClientsAreLimitedByNetwork`).

Each row is exercised by a test that kills the dependency under a running component, checks that it
denies, brings the dependency back and checks that the same component serves again without a restart
(`make outage-test`; which test proves which row: [OPERATIONS.md, Outage drills](OPERATIONS.md#outage-drills)).

## Tokens (services/auth)

- **Signing** (ADR 0006): Ed25519. Only auth holds private keys (`JWT_SIGNING_KEYS`). Services verify
  with the public keys, fixed (`JWT_PUBLIC_KEYS`) or fetched from auth's JWKS (`JWT_JWKS_URL`,
  `/internal/jwks` over mutual TLS; `/auth/.well-known/jwks.json` publicly). A compromised service can
  verify tokens but never mint one.
- **Key ids and rotation**: every token names its key (`kid`). To rotate, add a new key second in
  `JWT_SIGNING_KEYS` (and to `JWT_PUBLIC_KEYS`), then move it first, then remove the old key after the
  longest token lifetime; verifiers on JWKS pick keys up by themselves. The steps are in
  [OPERATIONS.md](OPERATIONS.md#rotating-keys). `weft keys` generates keys.
- **Algorithm pinning**: every key set accepts EdDSA only, so `alg: none` and HS/EdDSA confusion fail.
  The legacy HS256 mode (`JWT_ALGORITHM=HS256` with a shared `JWT_SECRET`) is removed (ADR 0010);
  setting either variable stops the service at start-up.
- Access tokens: 15 minutes by default (5 min to 24 h), issuer written and checked when `JWT_ISSUER` is set (give each environment its own). Claims:
  `user_id`, `role`, optional `tenant_id`, `sid` (session), `amr`.
- Refresh tokens: 32 random bytes, stored only as a SHA-256 hash, rotated on every use. **Reuse of a
  consumed refresh token revokes the whole session** (theft detection). A refresh that fails because a
  store is unreachable answers 503 and leaves the token unspent, so the client retries with it.
  A token also carries its session id, issue time and expiry, signed by auth, so a used token is
  recognised for as long as it could have lived without the store remembering it. That part is not a
  secret and gives no access: only the stored record of the random part does.
  The stored record is signed with a key only auth holds (derived from `OTP_KEY`) and bound to its token, so
  a service that can write the shared store cannot make up a session. It can still delete revocation
  markers there: give each service its own Redis user (ACL) where that matters.
- One-time codes: 6 digits, HMAC'd with their own key (`OTP_KEY`), 5 minutes, single use (atomic
  take), burned after 5 wrong attempts. Each attempt is counted in the shared limits store before the
  code is compared, so parallel guesses across instances cannot compare more than 5 times per code. Wrong codes also feed a per-address lockout (5 failures in
  24 h lock 30 s, doubling to 5 min). Requests are limited per address (5 / 15 min) and per IP
  (30 / 15 min), and an IP may try 60 codes in 15 min over all addresses. `OTP_TTL` and `OTP_MAX_ATTEMPTS`
  cannot be set above 15 minutes and 10. The response never reveals whether an address has an account.
- Logout revokes the session; `/internal/users/{id}/revoke` signs a user out everywhere; role changes
  revoke existing tokens so the new role applies at once, and answer 503 when that fails, so the caller
  retries. A session or user revocation is remembered for at least 8 days and, in auth, longer than
  `REFRESH_TTL`; an issuer with refresh tokens of its own sets `jwt.Options.SessionTTL`. Revocation markers live in the shared
  `kv.Store`; each revocation is published on `account:events` (`pubsub`), and WebSocket hubs on every
  instance close the affected connections.

## Revocation store

Revocation markers live in the shared `kv.Store` ([ADR 0011](adr/0011-revocation-store-generation-marker.md)).
A store that is *down* fails closed (503). A store that is *up but empty* is the dangerous case: after a
`FLUSHALL`, a failover to an empty replica or a restore of an old snapshot, a missing marker would
read as "not revoked" and signed-out users would be signed in again.

- The store holds a generation marker, `jwt:store_generation`, with no lifetime. When it is missing,
  `jwt` assumes the store lost its data: it records the current second as a floor, and every token
  issued at or before that second is refused with 401 (`ErrTokenRevoked` wrapping `ErrStoreReset`).
  The auth service applies the same floor to refresh tokens, also when their record survived.
  Users sign in again; tokens issued afterwards work and can be revoked as usual. The new marker is
  written after the second has ended, and the request that noticed waits for it (up to one second), so
  nothing is accepted in between. It is logged at WARN.
- `Issue` writes the marker first, so a new token never lands in a store without history. A brand-new
  deployment, and the first start after upgrading to this behaviour, pass through the same path once.
  Dev managers (`APP_ENV=local|test`) skip it.
- Cost: none per verification beyond the revocation check itself. The generation marker is read in the
  same single request as the token, session and user markers (one `MGET` on Redis, through the optional
  `kv.BatchGetter`); a store without it is read marker by marker.
- **What it cannot detect:** losing some markers while the generation marker survives. Run the store so
  that cannot happen: persistence on (Redis AOF, as `deploy/docker-compose.yml` does), `maxmemory-policy
  noeviction` (any eviction policy may drop a revocation marker under memory pressure), and a replica
  promoted only when it has caught up. If you cannot, treat the worst case as a revoked token valid
  until it expires (access tokens: 15 minutes by default, at most 24 hours) and shorten `ACCESS_TTL`.
  weft does not check this for you: Redis can drop markers without any error, so the operator has to
  watch for it. [OPERATIONS.md](OPERATIONS.md#checking-the-revocation-store) lists the setting to verify
  and the counter to alert on.

## Transport

- `tlsx.ServerConfig` / `tlsx.ClientConfig` encode the policy: mutual TLS 1.2+ with the internal CA
  outside dev.
- The gateway is the only `PublicListener`: TLS with `PUBLIC_TLS_*` or plain behind a terminator;
  with `WithInternalIdentity("api-gateway")` the same listener serves the mesh certificate to callers
  that dial that name and accepts client certificates (optional, internal CA only). Its
  `/readyz` and `/metrics` are served only on the internal `ADMIN_PORT`.
- **`ADMIN_PORT` has no authentication.** It is kept off the public listener, but anything that can
  reach the port can read `/metrics` and `/readyz` (service names, route and error counts, readiness of
  each backend). It serves no write operation. Restrict who can reach it with the network, not with
  weft: a network policy or firewall that admits only your monitoring system
  ([OPERATIONS.md](OPERATIONS.md#admin_port-and-the-network)).
- HTTP servers bound header time (5 s), request time (`HTTP_READ_TIMEOUT`, 60 s), header size (64 KiB),
  and bodies (1 MiB; 10 MiB under configured upload prefixes; the gateway passes up to 10 MiB on every
  route and leaves the smaller limit to the service behind it). A client that stops reading its response is
  disconnected after `HTTP_WRITE_TIMEOUT` (60 s), and `HTTP_MAX_CONNECTIONS` can cap how many are open. On
  HTTP/2 the write bound covers the connection, not a single stream the client has paused.
- A route registered under `/internal/` requires a certificate of the internal CA outside dev even when
  `ServicesOnly` was forgotten. `ServicesOnly` is still what names the callers and refuses the gateway.
- **Redis and MongoDB use TLS outside dev**: the drivers refuse a plaintext connection unless
  `REDIS_ALLOW_PLAINTEXT=true` or `MONGO_ALLOW_PLAINTEXT=true` says the network is trusted. A Redis URI that
  cannot be read is refused, never used as an address, and never quoted in the error.

## Data at rest

- `storage` encrypts every file with AES-256-GCM, the object key bound into the authenticated data.
- `DOCUMENT_ENCRYPTION_KEY` is a keyring: `"k2:<hex>,k1:<hex>"` encrypts with `k2` and decrypts with
  both; a key without an id reads files written before the keyring. Rotate by adding a key second,
  moving it first, running `Reencrypt` over the stored objects, then removing the old key
  ([OPERATIONS.md](OPERATIONS.md#rotating-keys)). The key id is part of the
  authenticated data, so a file cannot be relabelled to another key.

## Data handling

- Client errors carry a stable code and a request id only (`httpx.WriteSafeError`).
- Logs redact attributes whose key contains password, secret, token, authorization, cookie, otp or
  api key, and strip credentials from URIs (`kit/logx` `TestSecretAttributesAreRedacted`). Signed tokens
  (JWT) and `Bearer` credentials are also redacted anywhere in a message, string or error, and in security
  events. An opaque token cannot be recognised: do not log one.
- Traces never carry a query string: `drivers/otlp` hides it from the spans of requests and of service
  calls. Path segments are recorded, so keep secrets out of paths.
- Security events go through `httpx.Auditor` as structured log lines (`"msg":"security_event"`),
  optionally shipped to a sink. The log line is always written; shipping is queued and never slows a
  request, and what does not fit is counted (`Auditor.Dropped`). auth writes these `event_type`s, and
  operators can alert on them:

  | `event_type` | When | `actor_id` | `detail` |
  |---|---|---|---|
  | `login_success` | a code was accepted | the user | channel |
  | `otp_verify_failed` | a wrong, expired or spent code | | channel |
  | `otp_rate_limited` | too many code requests for an address, or too many requests or tries from one client | | channel |
  | `refresh_token_reuse` | a consumed refresh token came back; its session is revoked | | `session revoked`, or `session not revoked` when the store failed (the client got 503) |
  | `logout` | the user signed out | the user | |
  | `user_revoked` | another service signed the user out everywhere | the user | |
  | `role_changed` | another service changed the user's role | the user | the new role |

  Every event carries `client_ip` where there is a client, and none carries a code, a token or an
  address (`services/auth` `TestSecurityEventsAreAudited`).

## Tenant isolation

A token carries an optional `tenant_id`, verified with the rest of the claims, and `auth.ClaimsFrom`
hands it to the handler. **weft does not add a tenant filter to your queries**: a service that forgets
the filter on one query lets a user of one tenant read another tenant's data. The pattern that makes
that hard to do, shown in [`examples/orders`](../examples/orders/main.go):

1. **The tenant comes only from the token.** Never from a path, query or body of a public route; a
   caller can send any value there. (An internal service-to-service route has no end-user token, so the
   calling service passes the tenant it acts for, and it is applied the same way.)
2. **Every store method takes the tenant as an argument** (`get(ctx, tenant, id)`,
   `insert(ctx, tenant, order)`), and the store puts it in the filter and stamps it on what it writes.
   There is no method that reads one record without a tenant, so a handler cannot forget it, and a
   reviewer checks the pattern by reading one interface.
3. **Another tenant's record does not exist.** Answer 404, not 403, as for another user's record.
4. **A token without a tenant is a tenant of its own** (the empty one), not "all of them". A
   single-tenant deployment is the case where everyone has it. A service that must refuse such tokens
   returns 403 in its `tenantOf`.
5. **Test it with the same id in two tenants**, as `TestTenantIsolation` does: another tenant, the same
   user id in another tenant, a tenant id smuggled in the body or query, and no tenant at all.

Background work (events, jobs) has no token: put the tenant in the event and apply it the same way. A
query that must span tenants (a report, a migration) belongs in a separate, clearly named function that
only an operator role can reach.

## WebSockets

Exact origin allowlist (`WS_ORIGINS`), 64 KiB frames, ping/pong deadlines, a bounded send buffer
(slow clients are dropped), at most 10 connections per user per instance (oldest closed first).

## Supply chain

`go.sum` pins modules; `tools/versions.env` pins gate tools; Actions are pinned by SHA; images run as
non-root on distroless with a read-only root filesystem, no capabilities and `no-new-privileges` in
compose; the runtime base image is pinned by digest; images carry an SBOM, and stable release images build
provenance attestations. The daily upgrade job tests dependencies in a job without write access; the job
that opens the pull request accepts only the change recorded before those tests ran, and only version and
checksum lines in it (`scripts/check-upgrade-patch.sh`). Publishing images or a release by hand waits for the
review of the `release` environment.
