# Threat model

What weft defends against, what it relies on you to defend, and where it has gaps. It is the
reviewable counterpart of [SECURITY.md](SECURITY.md) (what the controls are) and of the decisions in
ADRs [0004](adr/0004-production-is-the-default.md), [0006](adr/0006-ed25519-tokens-with-key-rotation.md),
[0007](adr/0007-service-identity-from-certificates.md) and [0011](adr/0011-revocation-store-generation-marker.md).

Method: STRIDE (Spoofing, Tampering, Repudiation, Information disclosure, Denial of service, Elevation
of privilege) applied to each trust boundary in [SECURITY.md](SECURITY.md#trust-boundaries). Each row
names the control and the test that proves it. A row whose proof is **gap** has a linked issue; a
row whose proof is **operator** is a duty weft cannot do for you and the docs say so.

## Scope

**In scope:** the `kit` library and drivers, the ready services (`gateway`, `auth`, `notification`),
the generated service skeleton, and the default deployment in `deploy/`.

**Out of scope:** your own service's business logic and authorisation rules (weft gives you verified
identity and a role; deciding what a role may do is yours), the cloud account and the cluster under
the deployment, the email and SMS providers, and the browser. Where weft depends on one of these, the
dependency is listed under [Assumptions](#assumptions).

## Assets

| Asset | Why it matters |
|---|---|
| Token signing keys (`JWT_SIGNING_KEYS`) | Whoever holds one can sign in as anyone |
| The internal CA key and service certificates | A certificate named `gateway` or `<service>` is that service (ADR 0007) |
| Revocation markers (`jwt:*` in the shared store) | They are what makes logout and "sign out everywhere" real |
| Refresh tokens and one-time codes | Bearer credentials, stored only as hashes (SHA-256, HMAC) |
| `OTP_KEY`, `DOCUMENT_ENCRYPTION_KEY` | Protect codes and stored files |
| User data in MongoDB and files in `storage` | The data you were trusted with |
| Availability of the gateway and `auth` | Nobody signs in without `auth`; nothing is reached without the gateway |

## Actors

| Actor | Can |
|---|---|
| Anonymous internet client | Send any bytes to the gateway's public port |
| Signed-in user | Hold a valid token; try to reach other users' data or other roles' routes |
| Another tenant's user | Same, with a different `tenant_id` |
| Compromised service | Run code with that service's certificate and its environment |
| Network attacker inside the cluster | Observe or inject traffic between services, reach `ADMIN_PORT` |
| Operator or CI | Read secrets, change configuration, deploy |
| A malicious dependency | Run code in the build or in a service (supply chain) |

## Assumptions

1. The internal CA key is kept off the cluster, and only the platform issues service certificates.
2. The shared store (Redis) and MongoDB are reachable only from the services. They run with
   persistence and `noeviction` ([SECURITY.md](SECURITY.md#revocation-store)).
3. `ADMIN_PORT` (probes and metrics) is not routable from outside the cluster.
4. Something in front of the public listener terminates TLS, or `PUBLIC_TLS_*` is set.
5. Clocks are within a few seconds of each other (token times, lockouts).
6. The operator runs the documented rotation steps ([OPERATIONS.md](OPERATIONS.md#rotating-keys)).

## Boundary 1: internet to gateway

| # | Threat | STRIDE | Control | Proof |
|---|---|---|---|---|
| 1.1 | Reach a service's `/internal/` routes through the gateway, by plain, encoded (`%2f`), double-encoded or backslash paths | E | The gateway refuses `/internal/` in every spelling, and refuses encoded slashes and backslashes | `services/gateway` `TestHostilePaths`, `TestGatewayGuarantees` (G3, G4) |
| 1.2 | Smuggle a request or split a response with crafted headers (duplicate `Content-Length`, `Transfer-Encoding`, CRLF) | T | Go's HTTP parser rejects them before the proxy; the proxy re-serialises | `TestRequestSmuggling` |
| 1.3 | Send a client `X-Gateway-Secret`, `X-Internal-Token`, `X-Forwarded-For` or `X-Real-IP` to pass as the gateway or a trusted address | S | The gateway strips the secret headers and rewrites the forwarded address; `X-Forwarded-For` is believed only from `TRUSTED_PROXIES` | `TestSecretHeadersCannotBeSmuggled`, `TestSpoofedAddressesDoNotEscapeTheRateLimit`, `TestGatewayGuarantees` (G5, G6) |
| 1.4 | Exhaust the service with many requests from one address | D | Per-IP rate limit (`RATE_LIMIT_PER_MIN`); the store being down answers 429, never "allow" | `TestGatewayGuarantees` (G8), `TestOutageRateLimitDeniesAtTheGatewayAndRecovers` |
| 1.5 | Exhaust it with many addresses (a distributed flood) | D | None in weft: this is for the edge (CDN, load balancer, WAF) | **operator** (see [Assumptions](#assumptions) 4) |
| 1.6 | One user behind a shared address (NAT, a mobile carrier) is throttled by, or throttles, others | D | Not handled: the limit is per IP, not per user | **gap** [#107](https://github.com/omarmaarouf18/weft/issues/107) |
| 1.7 | Oversized request or response body, slow headers (slowloris) | D | Header time 5 s, request time `HTTP_READ_TIMEOUT`, header size 64 KiB, bodies 1 MiB (10 MiB under upload prefixes) | `TestOversizeRequests`, `kit/service` `TestBodyLimit`, `TestSlowHeadersAreCut`, `TestGatewayGuarantees` (G13) |
| 1.8 | A hostile web page calls the API with a signed-in user's browser | S, T | Exact CORS allowlist (`CORS_ORIGINS`), no wildcard with credentials; WebSocket origin allowlist (`WS_ORIGINS`) | `TestHostileOrigins`, `TestWebSocketOriginThroughTheGateway`, `kit/ws` `TestOriginPolicy`, `TestGatewayGuarantees` (G9) |
| 1.9 | Brute-force a one-time code or flood an address with codes | S, D | Six-digit HMAC'd codes, 5 attempts then burned, per-address lockout, per-address and per-IP request limits, same answer whether or not the address has an account | `services/auth` `TestFullSignInFlow`, `TestValidationAndRateLimit`, `kit/ratelimit` `TestAuthRateLimiter` |
| 1.10 | Learn whether an address has an account | I | Sign-in creates the account on the first verified code, so the request endpoint has no "unknown address" answer: it is always `202 {"status":"sent"}` | `services/auth` `TestOpenAPIContract` |
| 1.11 | Read internals from an error (stack trace, driver message, host name) | I | Client errors carry a stable code and a request id only | `kit/httpx` `TestWriteSafeError_SanitizesBodyKeepsStatus` |
| 1.12 | An upstream outage or slow backend holds gateway connections | D | Upstream failures answer 502/504 with a stable body; timeouts bound the call | `TestGatewayGuarantees` (G10) |

## Boundary 2: gateway to service

| # | Threat | STRIDE | Control | Proof |
|---|---|---|---|---|
| 2.1 | A pod in the cluster calls a service's public routes directly, skipping the gateway's limits | S, E | `BehindGateway` accepts public routes only from the certificate named `GATEWAY_IDENTITY`, outside dev | `kit/auth` `TestFromGatewayWithoutCertificates`, `kit/service` `TestBehindGateway`, `TestServiceIdentityFromCertificates` |
| 2.2 | Run in production without mTLS by mistake (a typo in `APP_ENV`, missing files) | S | Production is the default: any value but `local`/`test` is production, and a service refuses to start with plain or server-only TLS | `kit/service` `TestProductionRefusesUnsafeConfig`, `TestCheckEnvRunsTheStartupChecks` |
| 2.3 | A forged or tampered access token | S, T | Ed25519 signature checked per request; the algorithm is pinned per key set (`alg: none` and HS256 confusion fail) | `kit/auth/jwt` `TestAlgorithmConfusionIsRefused`, `TestHS256TokensAreRejectedByEveryVerifier`, `TestRejectsForeignAlgorithmsAndIssuers` |
| 2.4 | A token for a signed-out user or a revoked session is still accepted | E | Token, session and user markers in the shared store, checked on every request; a store that is down answers 503 | `kit/auth/jwt` `TestRevocation`, `TestFailsClosedWhenStoreIsDown`, `drivers/redis` `TestOutageRevocationFailsClosedAndRecovers` |
| 2.5 | The revocation store is emptied (`FLUSHALL`, failover to an empty replica) and revoked tokens come back | E | A generation marker: a missing marker rejects every token issued before the loss | `kit/auth/jwt` `TestFlushedStoreDoesNotResurrectRevokedTokens`, `TestTokenFromTheSecondOfTheFlushIsRejected` |
| 2.6 | Revocation markers are *partly* lost (eviction under memory pressure, a stale replica) while the generation marker survives | E | Not detectable by weft. Mitigation: persistence on, `noeviction`, a short `ACCESS_TTL`. The worst case is a revoked token valid until it expires | **operator** ([SECURITY.md](SECURITY.md#revocation-store)); **gap** [#108](https://github.com/omarmaarouf18/weft/issues/108) (monitor for it) |
| 2.7 | The key set cannot be fetched (the issuer is down) and verifiers accept anything, or reject everything | S, D | Cached keys keep working; nothing cached answers 503, not "valid"; a forged token under a known `kid` is refused | `kit/auth` `TestIssuerOutageFailsClosedAndRecovers`, `kit/auth/jwt` `TestRemoteKeysFailClosedWithoutCache` |
| 2.8 | A user reads or changes another user's data | I, E | Services check ownership; notification answers `404` for another user's id | `services/notification` `TestOpenAPIContract`, `TestInboxLivePushAndBus`. Your own services must do the same: **operator** (your code) |
| 2.9 | One tenant reaches another tenant's data | I, E | The `tenant_id` claim is verified and available to handlers; weft does not enforce a tenant filter in a store | **gap** [#109](https://github.com/omarmaarouf18/weft/issues/109) |
| 2.10 | A long-lived WebSocket keeps working after logout or suspension | E | Revocations are published on `account:events`; every instance's hub closes the connections | `kit/ws` `TestCrossInstanceRoomsUsersAndRevocation`, `TestAccountEventFixturesDisconnect` |
| 2.11 | One user opens thousands of sockets | D | At most 10 connections per user per instance; 64 KiB frames; slow readers dropped | `kit/ws` `TestConnectionsPerUserAreCapped`, `services/notification` `TestSocketClosesOnOversizedFrame` |

## Boundary 3: service to service

| # | Threat | STRIDE | Control | Proof |
|---|---|---|---|---|
| 3.1 | A compromised service calls another service's `/internal/` routes it should not reach | E | Internal routes name the services allowed (`ServicesOnly("billing")`); identity is the first DNS SAN of the verified certificate; a service cannot pass as the gateway | `kit/auth` `TestServicesOnlyFailsClosedByDefault`, `kit/service` `TestServiceIdentityFromCertificates`, `kit/grpcx` `TestCallerIdentityFromCertificates` |
| 3.2 | A service calls a route with no verified certificate (dev settings left on) | S | Outside dev the call is refused with 401; built by hand, `ServiceOptions` refuses unless `AllowWithoutCertificate` is set | `TestServicesOnlyFailsClosedByDefault` |
| 3.3 | A service is tricked into calling an attacker's URL (SSRF through a configured or user-supplied address) | I, T | `svcclient` takes a service name and a relative path, refuses absolute URLs, caps response size | `kit/svcclient` `TestRejectsAbsolutePaths`, `TestResponseOverTheCapReturnsErrResponseTooLarge` |
| 3.4 | A service certificate is stolen, or its CA is | S, E | Certificates are short-lived by your policy; weft reads them at start only and has no revocation list | **gap** [#44](https://github.com/omarmaarouf18/weft/issues/44) (reload without restart); **gap** [#110](https://github.com/omarmaarouf18/weft/issues/110) (revocation and CA-compromise runbook) |
| 3.5 | Anything inside the cluster reads `/metrics` or `/readyz` | I | They are served on `ADMIN_PORT`, never on the public listener. No authentication on that port | **operator** (network policy; reference manifests: [#48](https://github.com/omarmaarouf18/weft/issues/48)); **gap** [#111](https://github.com/omarmaarouf18/weft/issues/111) (state it in the docs and the manifests) |
| 3.6 | A forged event on the bus or the `account:events` channel | S, T | The store is reachable only from services (assumption 2). Consumers decode with a fixed schema, ignore unknown fields, and dead-letter what does not parse | `services/notification` `TestNotificationsSendInvalidIsDeadLettered`, `kit/ws` `TestUnrecognisedAccountEventsAreIgnored` |
| 3.7 | A poison message blocks a consumer | D | Retries are bounded; the message then goes to the dead-letter stream | `kit/bus` conformance suite, `drivers/redis` `TestOutageBusConsumerResumesWithoutLoss` |
| 3.8 | A dependency outage turns into "allow" | E | Every check in the [fail-closed table](SECURITY.md#fail-closed) denies when it cannot run, and the same component recovers without a restart | `make outage-test` ([OPERATIONS.md](OPERATIONS.md#outage-drills)) |

## Boundary 4: user to data

| # | Threat | STRIDE | Control | Proof |
|---|---|---|---|---|
| 4.1 | A stolen refresh token is used in parallel with its owner | S | Refresh tokens rotate on every use; presenting a consumed token revokes the whole session | `services/auth` `TestFullSignInFlow` |
| 4.2 | The refresh-token or code store is read (a Redis dump) | I | Refresh tokens are stored as SHA-256 hashes, codes as HMACs under `OTP_KEY`; neither can be replayed from the store | `services/auth` `TestGoldenFormats`, `TestRunbookOTPKey` |
| 4.3 | A stolen access token is used until it expires | S | Short lifetime (15 minutes by default); `jti`, session and user revocation; role changes revoke existing tokens | `kit/auth/jwt` `TestRevocation`, `services/auth` `TestPhoneAndInternalRevoke` |
| 4.4 | Stored files are read from disk or a backup | I | AES-256-GCM per file with the object key bound into the authenticated data; a file cannot be relabelled to another key | `kit/storage` `TestLocalStorage_EncryptionAtRest`, `TestLocalStorage_EncryptionProperties`, `TestGolden` |
| 4.5 | A stored file is replaced, swapped with another, or truncated | T | The GCM tag covers the whole file and its key; a changed byte fails to open | `kit/storage` `TestLocalStorage_CorruptFile`, `TestGolden` |
| 4.6 | Path traversal or a symlink through a file key | T, I | Keys must be canonical UUIDs; the store opens files through `os.Root` | `kit/storage` `TestLocalStorage_HardenedKeyValidationAndContainment`, `TestLocalStorage_SymlinkContainment` |
| 4.7 | Secrets, tokens or codes written to logs | I | Log attributes whose key looks secret are redacted; URIs lose credentials | `kit/redact` tests (`TestRedactURI_*`), `kit/httpx` `TestWriteSafeError_SanitizesBodyKeepsStatus` |
| 4.8 | Weak passwords where an app uses them | S | `kit/passwordpolicy` (length, common-password list); the ready services use codes, not passwords | `kit/passwordpolicy` tests |
| 4.9 | Who did what cannot be reconstructed (repudiation) | R | Security events (login, failure, lockout, revocation, refresh reuse) go through `httpx.Auditor` as structured log lines | **gap** [#112](https://github.com/omarmaarouf18/weft/issues/112): no test asserts each event, and there is no tamper-evident sink; the log pipeline's durability is the **operator**'s |

## Boundary 5: operator to secrets

| # | Threat | STRIDE | Control | Proof |
|---|---|---|---|---|
| 5.1 | A weak, placeholder or missing secret in production | S | Secrets under 32 bytes or placeholder values stop the service at start; `-check-env` reports every problem and prints no value | `kit/service` `TestProductionRefusesUnsafeConfig`, `TestCheckEnvExitCodes` |
| 5.2 | A secret in a process listing or a crash dump | I | Any variable can come from a file (`NAME_FILE`) | `kit/config` `TestValuesFromFiles` |
| 5.3 | A signing key must be replaced after a leak, without signing everyone out for long | E | Key ids and rotation: add, promote, then remove after the longest token lifetime. The steps are tested end to end | `kit/auth/jwt` `TestRunbookTokenSigningKeys`, `kit/storage` `TestRunbookFileEncryptionKeys`, `services/auth` `TestRunbookOTPKey`, `kit/tlsx` `TestRunbookServiceCertificates` |
| 5.4 | A legacy shared secret is still configured and silently trusted | S | The legacy modes are removed; setting one stops the service and names the replacement | `kit/service` `TestRemovedAuthSettingsAreRefused` |
| 5.5 | The release or the build is tampered with | T | `go.sum` and `tools/versions.env` pin modules and tools; Actions pinned by SHA; images non-root, distroless, read-only root filesystem, with build provenance | CI (`make check`: govulncheck, gosec, gitleaks, actionlint); release hardening: **gap** [#29](https://github.com/omarmaarouf18/weft/issues/29) |
| 5.6 | A vulnerability is reported privately and there is nowhere to send it | I | A security policy and a supported-versions rule | **gap** [#42](https://github.com/omarmaarouf18/weft/issues/42) |

## Residual risk and gaps

Accepted, with the reason:
- **Distributed flood and volumetric DoS** (1.5): the edge's job; weft's limits protect the process, not the link.
- **Partial loss of revocation markers** (2.6): cannot be detected from inside the store; the cost is bounded by `ACCESS_TTL`.
- **A compromised service holds its own data and its own certificate** (3.1, 3.4): weft limits what that certificate can call, not what the service can do with its own database.
- **Tenant isolation inside your stores** (2.9) and **authorisation of your own routes** (2.8): weft supplies verified identity; checks on data are your service's.

Gaps, each tracked:

| Gap | Issue |
|---|---|
| Certificate and CA reload without restart | [#44](https://github.com/omarmaarouf18/weft/issues/44) |
| Certificate revocation and CA compromise: what an operator does | [#110](https://github.com/omarmaarouf18/weft/issues/110) |
| Per-user and per-route rate limits at the gateway | [#107](https://github.com/omarmaarouf18/weft/issues/107) |
| A way to notice partial loss of revocation markers | [#108](https://github.com/omarmaarouf18/weft/issues/108) |
| Tenant isolation is the service's job: a helper or a documented pattern | [#109](https://github.com/omarmaarouf18/weft/issues/109) |
| `ADMIN_PORT` has no authentication: say so, and ship a network policy | [#111](https://github.com/omarmaarouf18/weft/issues/111) |
| Audit events: no test per event, no tamper-evident sink | [#112](https://github.com/omarmaarouf18/weft/issues/112) |
| Fuzz and goroutine-leak tests of the parsers | [#37](https://github.com/omarmaarouf18/weft/issues/37) |
| A coverage floor for the security-critical packages | [#38](https://github.com/omarmaarouf18/weft/issues/38) |
| Release automation hardening | [#29](https://github.com/omarmaarouf18/weft/issues/29) |
| Security policy for reports | [#42](https://github.com/omarmaarouf18/weft/issues/42) |
| An independent review of this model and the code | [#47](https://github.com/omarmaarouf18/weft/issues/47) |

## Keeping it true

A change that adds a boundary, a credential, a route family or a store updates this page in the same
pull request. A row's proof is a test name: if the test is renamed or removed, the row is wrong, so
`kit/internal/threatmodel` checks that every `Test...` name on this page still exists in the source
(and that every issue link in the gap table is to this repository).
