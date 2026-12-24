# Threat model

What can go wrong at each trust boundary of a weft deployment, what stops it, and the test that
proves the control works. The controls themselves are described in [SECURITY.md](SECURITY.md); this
document is the reviewable list behind it.

**Method.** STRIDE per boundary: **S**poofing, **T**ampering, **R**epudiation, **I**nformation
disclosure, **D**enial of service, **E**levation of privilege. The boundaries are those of
[SECURITY.md](SECURITY.md#trust-boundaries), plus the operator's secrets.

**Rule.** Every row names a test. A change that adds or removes a control updates its row in the
same pull request, and a threat found without a control is fixed, with its test, before its row is
added. Tests are named `package` `TestName`; `make check` runs all of them. `kit/internal/threatmodel` fails when a test named on this page no longer exists, so a
renamed or deleted test cannot leave a row claiming a proof that is gone.

## Assets

- Signing keys (`JWT_SIGNING_KEYS`), the one-time code key (`OTP_KEY`), file encryption keys
  (`DOCUMENT_ENCRYPTION_KEY`), the internal CA and service certificate keys.
- Access tokens, refresh tokens, one-time codes.
- User data in the services and in `storage`.
- The shared stores: revocation markers and rate-limit counters (`kv.Store`, `ratelimit.Store`).
- The audit trail.

## Internet → gateway

| | Threat | Control | Test |
|---|---|---|---|
| S | A client forges its address to escape the rate limit or to mislead the logs and the upstream | `X-Forwarded-For` trusted only from `TRUSTED_PROXIES`, and read from the right, so what a client wrote before an appending proxy is not used; the upstream gets one address in `X-Forwarded-For` and `X-Real-IP`; a client's `Forwarded` is dropped | `services/gateway` `TestSpoofedAddressesDoNotEscapeTheRateLimit`, `TestAppendingProxyCannotBeUsedToPickABucket`, `TestGatewayGuarantees` (G6) |
| S | A client sends the removed shared-secret headers to a backend that still trusts them | `X-Internal-Token` and `X-Gateway-Secret` are deleted from every request | `services/gateway` `TestSecretHeadersCannotBeSmuggled`, `TestGatewayGuarantees` (G5) |
| E | A client reaches a service-to-service route | `/internal/` refused in any case and position, encoded dots and slashes and backslashes refused | `services/gateway` `TestHostilePaths`, `TestGatewayGuarantees` (G3, G4) |
| T | Request smuggling slips a second request past the gateway's checks | conflicting or malformed framing refused | `services/gateway` `TestRequestSmuggling` |
| D | Request flood | per-address limit counted in the shared store, so it holds across instances; an IPv6 client counts by its /64; store down → 429 | `services/gateway` `TestGatewayGuarantees` (G8), `TestOutageRateLimitDeniesAtTheGatewayAndRecovers`; `kit/ratelimit` `TestIPv6ClientsAreLimitedByNetwork` |
| D | Oversize or slow requests hold connections and memory | header time 5 s, header size 64 KiB, body 1 MiB (10 MiB at the gateway and on upload routes); a client that stops reading is cut after 60 s; optional cap on open connections | `services/gateway` `TestOversizeRequests`; `kit/service` `TestSlowHeadersAreCut`, `TestBodyLimit`, `TestClientThatStopsReadingIsDisconnected`, `TestMaxConnections` |
| S | Another site's page calls the API with the user's browser | exact CORS allowlist | `services/gateway` `TestHostileOrigins` |
| S | Another site's page opens a WebSocket as the user | exact origin allowlist (`WS_ORIGINS`), through the gateway too | `kit/ws` `TestOriginPolicy`; `services/gateway` `TestWebSocketOriginThroughTheGateway` |
| I | Probes and metrics are reachable from the internet | `/readyz` and `/metrics` only on the internal `ADMIN_PORT` | `kit/service` `TestPublicListenerKeepsMetricsInternal` |

## Gateway → service

| | Threat | Control | Test |
|---|---|---|---|
| S | Something on the internal network calls a service's public routes directly, skipping the gateway | mutual TLS; public routes accept only the certificate named `GATEWAY_IDENTITY` | `kit/service` `TestBehindGateway` |
| T, I | Internal traffic is read or changed in transit | mutual TLS 1.2+ with the internal CA; production refuses plain or server-only TLS | `kit/tlsx` `TestTLSUtil_FailureModes`; `kit/service` `TestProductionRefusesUnsafeConfig` |
| T, I | Traffic to Redis or MongoDB, passwords included, is read or changed in transit | outside dev the drivers refuse a connection without TLS unless it is allowed explicitly | `drivers/redis`, `drivers/mongo` `TestPlaintextIsRefusedOutsideDev`; `drivers/redis` `TestSentinelFollowsTheWholeURI` |
| E | A route is mounted without an identity check, or a request arrives without a certificate | `ServicesOnly` and `BehindGateway` refuse callers without a verified certificate outside dev; options built by hand refuse them unless set explicitly; a route under `/internal/` needs a certificate even without `ServicesOnly` | `kit/auth` `TestServicesOnlyFailsClosedByDefault`, `TestFromGatewayWithoutCertificates`; `kit/service` `TestInternalRouteNeedsACertificateOnAPublicListener` |

## Service → service

| | Threat | Control | Test |
|---|---|---|---|
| E | A compromised service calls internal routes that are not meant for it, or the gateway calls an internal route | each internal route names the services allowed to call it, read from the caller's certificate; the gateway is never one | `kit/service` `TestServiceIdentityFromCertificates`; `kit/auth` `TestServicesOnlyFailsClosedByDefault` |
| E | The same over gRPC | the same rule in the gRPC interceptors; `AllowServices` names the callers | `drivers/grpc/grpcx` `TestCallerIdentityFromCertificates`; `drivers/grpc` `TestAllowServicesIsEnforced` |
| E | A compromised service gives itself a role, signs users out or sends notifications in the product's name | auth and notification admit only the services in `INTERNAL_CALLERS`; unset admits none | `services/auth` `TestInternalUsersOnlyForListedServices`; `services/notification` `TestInternalSendOnlyForListedServices` |
| S | A compromised service writes a refresh record for another user into the shared store | records are signed with auth's key and bound to their token | `services/auth` `TestForgedRefreshRecordIsRefused` |
| S | A compromised service mints tokens | only auth holds private keys; every other service has a verify-only key set (`ErrCannotSign`) | `kit/auth/jwt` `TestEd25519IssueAndVerifyWithKeyID` |
| S | A service client is pointed at another host through a crafted path | `svcclient` refuses absolute URLs as paths | `kit/svcclient` `TestRejectsAbsolutePaths` |
| D | A peer answers with an endless body | responses are capped (`ErrResponseTooLarge`) | `kit/svcclient` `TestResponseOverTheCapReturnsErrResponseTooLarge` |
| T, D | A malformed event on the bus breaks a consumer | invalid events go to the dead-letter stream and the consumer carries on | `services/notification` `TestNotificationsSendInvalidIsDeadLettered` |

## End user → data

| | Threat | Control | Test |
|---|---|---|---|
| S | A forged token: `alg: none`, HS/EdDSA confusion, another issuer | every key set accepts EdDSA only; issuer checked; HS256 removed | `kit/auth/jwt` `TestAlgorithmConfusionIsRefused`, `TestHS256TokensAreRejectedByEveryVerifier`, `TestRejectsForeignAlgorithmsAndIssuers` |
| S | A stolen access token is used after logout, a sign-out everywhere or a role change | revocation markers for token, session and user, checked by every service | `kit/auth/jwt` `TestRevocation`; `services/auth` `TestPhoneAndInternalRevoke`, `TestOpenAPIContract` |
| S | Revoked tokens work again after the store is emptied (flush, failover, old snapshot) | generation marker: tokens issued before the store lost its data are refused | `kit/auth/jwt` `TestFlushedStoreDoesNotResurrectRevokedTokens`, `TestTokenFromTheSecondOfTheFlushIsRejected`, `TestConcurrentVerifiesAfterAFlush` |
| S | A stolen refresh token | rotated on every use; reuse of a consumed one revokes the whole session, for as long as any refresh token of it lives | `services/auth` `TestFullSignInFlow`, `TestRevokedSessionStaysRevoked` |
| S | Guessing a one-time code, from one instance or many in parallel | 5 attempts per code, each counted in the shared limits store before the code is compared; per-address lockout; request limits per address and per IP; a limit per IP on the codes tried over all addresses; store down → refused | `services/auth` `TestFullSignInFlow`, `TestParallelGuessesStayWithinTheAttemptBudget`, `TestAttemptStoreDownFailsClosed`, `TestValidationAndRateLimit`, `TestVerifyIsLimitedPerClientAddress`, `TestOTPLimitsCannotBeTurnedOff` |
| I | Finding out which addresses have an account | requesting a code and a wrong code answer the same for every address | `services/auth` `TestResponsesDoNotRevealWhetherAnAccountExists` |
| I | A user of one tenant reads another tenant's data | the tenant is taken from the verified token and is part of every store query; weft does not add the filter, so a service follows the pattern ([SECURITY.md, Tenant isolation](SECURITY.md#tenant-isolation)) | `examples/orders` `TestTenantIsolation` |
| I | Reading or changing another user's resources | ownership checked in the service; someone else's resource answers 404 | `services/notification` `TestInboxLivePushAndBus`, `TestOpenAPIContract` |
| S | A signed-out user keeps a live WebSocket | revocations are announced on `account:events`; hubs on every instance close the connections | `kit/auth/jwt` `TestRevocationsAreAnnounced`; `kit/ws` `TestCrossInstanceRoomsUsersAndRevocation` |
| E | A check cannot run (store down, keys unavailable) and the request is let through | fail closed: 401, 429 or 503, and recovery without a restart | `kit/auth/jwt` `TestFailsClosedWhenStoreIsDown`, `TestRemoteKeysFailClosedWithoutCache`; `kit/auth` `TestIssuerOutageFailsClosedAndRecovers`; `kit/ratelimit` `TestNoStoreFailsClosed`, `TestStoreErrorsFailClosed`, `TestLockoutFailsClosed`; the outage drills in [OPERATIONS.md](OPERATIONS.md#outage-drills) |
| D | WebSocket connections or frames exhaust a service | 10 connections per user per instance, 64 KiB frames | `kit/ws` `TestConnectionsPerUserAreCapped`; `services/notification` `TestSocketClosesOnOversizedFrame` |
| R | A user or an operator denies a sign-in, a sign-out or an account change | security events go to the audit trail with actor, tenant and client address | `services/auth` `TestSecurityEventsAreAudited`; `kit/httpx` `TestAuditLineCarriesEveryField`, `TestAuditShipsToTheSinkAndDrainsOnClose` |
| I | Errors show internals to the client | clients get a stable code and a request id only | `kit/httpx` `TestWriteSafeError_SanitizesBodyKeepsStatus` |
| T, I | A stored file is read, changed, swapped with another or relabelled to another key | AES-256-GCM with the object key and key id in the authenticated data | `kit/storage` `TestLocalStorage_EncryptionProperties`, `TestKeyringRefusesWhatItCannotRead` |
| E | A storage key escapes the storage root | keys validated; symlinks and paths outside the root refused | `kit/storage` `TestLocalStorage_HardenedKeyValidationAndContainment`, `TestLocalStorage_SymlinkContainment` |

## Operator → secrets

| | Threat | Control | Test |
|---|---|---|---|
| E | A typo or a missing `APP_ENV` runs production in dev mode | only `local` and `test` are dev; anything else is production | `kit/config` `TestDevAndDefaults` |
| I | Weak, placeholder or missing keys in production | the service refuses to start and lists every problem | `kit/service` `TestProductionRefusesUnsafeConfig`; `services/auth` `TestProductionNeedsSigningAndOTPKeys` |
| I | A secret is printed in a start-up error | errors name the variable, never the value | `kit/config` `TestCollectsAllErrors`; `kit/service` `TestProductionRefusesUnsafeConfig` |
| I | Secrets live in the process environment | any variable can be read from a file (`NAME_FILE`) | `kit/config` `TestValuesFromFiles` |
| I | Secrets end up in logs | attributes named like secrets and credentials in URIs are redacted | `kit/logx` `TestSecretAttributesAreRedacted`, `TestCredentialsInURIsAreRedacted`; `kit/redact` `TestRedactURI_StripsUserinfo`, `TestRedactURI_RedactsCredentialQueryParams` |
| I | One-time codes reach the logs in production | log-only code senders are refused outside dev | `services/auth` `TestProductionRefusesLogSenders` |
| I | A copy of the shared store (backup, replica, memory dump) is used to sign in | one-time codes and refresh tokens are stored only as keyed or plain hashes | `services/auth` `TestTheStoreHoldsNoUsableCode` |
| E | A removed legacy mode (HS256, shared headers) is left switched on | the removed settings stop the service at start-up | `kit/service` `TestRemovedAuthSettingsAreRefused` |
| S | A leaked key keeps working because rotation is too hard to do | documented rotation for every key, each step tested | `kit/auth/jwt` `TestRotation`, `TestRunbookTokenSigningKeys`; `kit/storage` `TestKeyRotation`, `TestRunbookFileEncryptionKeys`; `kit/tlsx` `TestRunbookServiceCertificates`; `services/auth` `TestRunbookOTPKey` |
| T, I | A committed secret or a known-vulnerable dependency | gitleaks and govulncheck in the gate; modules and tools pinned | `make check` stages `gitleaks` and `govulncheck` |

## Known limits

Gaps found while writing this model. None is a broken promise of v1; each is documented, with what to do
about it, and the first and last may get a feature in a v1.x release (a backward-compatible addition).

| Limit | What it means | Where it is documented |
|---|---|---|
| The gateway limits per client address only | users behind one address share a budget; no per-route or per-user limit. Add them at the edge or in the service | [gateway.md, G8](gateway.md) (#107) |
| Partial loss of revocation markers is not detected | eviction under memory pressure or a stale replica promoted, with the generation marker intact. The operator checks Redis settings and alerts on evictions | [OPERATIONS.md, Checking the revocation store](OPERATIONS.md#checking-the-revocation-store) (#108) |
| Tenant filtering is the service's job | weft verifies and hands over `tenant_id`; a query without the filter leaks. A pattern and a test are in `examples/orders` | [SECURITY.md, Tenant isolation](SECURITY.md#tenant-isolation) (#109) |
| No certificate revocation | a stolen certificate works until it expires; a stolen CA key is total. Runbook: short lifetimes, replace the CA | [OPERATIONS.md, A stolen certificate or CA key](OPERATIONS.md#a-stolen-certificate-or-ca-key) (#110) |
| `ADMIN_PORT` has no authentication | `/metrics` and `/readyz` are readable by anything that reaches the port; restrict it with a network policy | [OPERATIONS.md, ADMIN_PORT and the network](OPERATIONS.md#admin_port-and-the-network) (#111) |
| The audit trail is a log, not a tamper-evident store | events are emitted and tested; shipping them to a store the service cannot rewrite is the operator's | [SECURITY.md, Data handling](SECURITY.md#data-handling) |

## What the deployment provides

These are outside weft's code. The controls above assume them; most are on the
[production checklist](OPERATIONS.md#production-checklist).

- **TLS at the edge** in front of the gateway, or `PUBLIC_TLS_*` on it, and `TRUSTED_PROXIES` set to
  exactly that terminator.
- **The internal CA's private key** is kept off the service hosts. Service certificates are issued
  with short lifetimes and rotated: weft does not read certificate revocation lists, so a
  certificate is trusted until it expires.
- **The shared store** runs with persistence on and `maxmemory-policy noeviction`, as
  [SECURITY.md, Revocation store](SECURITY.md#revocation-store) explains.
- **Applications** built on weft check ownership and tenant on their own resources, as the weft
  services do; a valid token says who the user is, not what they may read.
- **Hosts and images** run as shipped: non-root, read-only root filesystem, no capabilities.
