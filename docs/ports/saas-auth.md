# Port report: saas-core auth-service on weft

The fourth service rebuilt on weft, after [`saas-chat`](saas-chat.md), [`saas-notification`](saas-notification.md)
and [`saas-gateway`](saas-gateway.md), as a normal port on the kit (the ready `services/auth` is not
grown, by the owner's decision).

Code: [`ports/saas-auth`](../../ports/saas-auth). Original: `saas-core/services/auth-service`.

## Size

Counted the same way on both sides (`wc -l` over `*.go`, tests apart; generated files excluded).

| | Original | weft port | Change |
|---|---|---|---|
| Production Go lines | 7,750 | 7,599 | −2 % |
| Test lines | 14,527 | 14,335 | (the original's 36 test files are kept and adapted, plus 2 new ones) |
| Binary, as the Dockerfile builds it (`-trimpath -ldflags="-s -w"`, `CGO_ENABLED=0`) | 14.6 MiB | 14.8 MiB (gRPC and OpenTelemetry are opt-in drivers, not linked) | |
| Packages linked | 398 | 335 | |

The saving is small on purpose. An auth service is almost all contract: sign-up and sign-in, OTP
handling, password reset, e-mail change, KYB/KYE review, account suspension, saved addresses, device
tokens, the merged admin audit. The port keeps that code as it was (the handlers, the MongoDB store, the
OTP encryption, the encrypted document storage, the models) and replaces the plumbing: configuration,
server and client mTLS, token issue and verification, revocation, the Redis limiters, security-event
shipping, probes, metrics, request ids, panic recovery and shutdown now come from the kit. The e-mail
client is also smaller: it speaks to Resend over `net/http` instead of the vendor SDK.

## Contract kept

- All routes of the original, with the same paths, methods, status codes, error bodies and
  validation: `/auth/signup`, `/auth/login`, `/auth/verify-otp`, `/auth/resend-otp`, `/auth/refresh`,
  `/auth/logout`, `/auth/user` (GET, PATCH, PUT, DELETE), `/auth/restore-key/*`, `/auth/user/public-profile`, password reset and
  e-mail change flows, `/auth/kyb/upload`, `/auth/kye/upload`, `/auth/documents/view`, the reviewer
  and KYB/KYE review routes, `/auth/accounts*`, the saved-address routes, `/auth/internal/*`,
  `/admin/audit` and `/auth/admin/audit`, `GET /health`, `GET /`.
- Same MongoDB database layout (collections `users`, `audit_log`, `reviewers`, `pending_signups`,
  `pending_email_changes`, `admin_audit`, `restore_keys`), same indexes, same OTP encryption at rest.
- Same token claims and Redis revocation keys (`jwt:denylist:`, `jwt:sid:`, `jwt:invalidated_before:`),
  so a token issued before a swap is still checked against the same revocations. Same signing key
  format (`JWT_SIGNING_KEYS`, `kid:base64(seed)`), so the same keys work.
- Same encrypted document format on disk and the same signed view URLs (`internal/docstorage` is the
  original `shared/infra/storage`), so documents stored by the original are readable.
- Same account deletion: `DELETE /auth/user` closes the account at once and ends its sessions; a sign-in
  within 30 days reopens it; after that an hourly task erases it in user-, notification- and chat-service
  first and in auth-service last, so a failed erase is repeated as a whole.
- Same Android restore keys (sign-in on a new device without typing). They are off, and the endpoints
  answer 503 `restore_keys_disabled`, until `RESTORE_KEY_RP_ID` and `RESTORE_KEY_ORIGINS` are both set.
- Body limits: 1 MiB, 10 MiB for `/auth/kyb/upload` and `/auth/kye/upload`.
- Same limiter behaviour: 4 attempts then 30 s growing to 5 min per IP and per e-mail; reviewer
  sign-in locks a client for five minutes on its third failure and restarts the count; a global
  ceiling locks every reviewer sign-in for five minutes after 20 failures within five minutes; a
  limiter that cannot reach its store denies (fail closed, with 503: see the changes below).
- `dev_otp` in responses only with `APP_ENV=local`, and the service refuses `APP_ENV=local` together
  with `CLOUDWATCH_LOG_GROUP`; it refuses the published development `DOCUMENT_ENCRYPTION_KEY` outside
  dev.

## Intentional changes

| Change | Why |
|---|---|
| Callers are identified by their mTLS certificate name, not by `X-Internal-Token` / `X-Gateway-Secret` | ADR 0010 removed the shared secrets. `/auth/internal/*` accepts the certificates in `INTERNAL_CALLERS` (default `user-service,notification-service,chat-service,reviewer-console`); reviewer routes accept `REVIEWER_CALLERS` (default `reviewer-console`) plus the reviewer token; `GET /auth/user` returns the internal view to the same internal callers. The original accepted any holder of a certificate **and** the shared token. |
| The gateway certificate never reaches `/auth/internal/*` or the reviewer routes | Public traffic carries the gateway's certificate, so it cannot also stand for an internal caller. The gateway's own reviewer verification therefore has its own path, `GET /internal/reviewer/verify`, which accepts the gateway certificate only (and the reviewer token). `GET /auth/reviewer/verify` stays for chat-service, user-service and the console. |
| The client address is believed only from the gateway certificate (`GATEWAY_IDENTITY`) | The original believed `X-Forwarded-For` whenever the shared gateway secret matched. `X-Console-Client-IP` is believed only from reviewer proxies (reviewer-console, the internal callers and the gateway). |
| Tokens are Ed25519 only: `JWT_SIGNING_KEYS` required outside dev; HS256 and `JWT_SECRET` are not supported | The kit refuses `JWT_SECRET` (ADR 0010). The original's Ed25519 mode is kept as it was. Access token lifetime stays 24 h (`ACCESS_TTL`; the kit allows 5 min to 24 h). |
| A limiter that cannot reach its store answers 503 with `Retry-After: 30`, reviewer routes included | The original answered 429 "too many failed attempts", which blames the user and names a lockout that does not exist. The request is still denied; the 429 for a real lockout is unchanged. |
| `GET /internal/jwks` (new) | The public keys for the services that verify tokens (`JWT_JWKS_URL`). Any service certificate; no private material. |
| `POST /auth/email-change/request` requires the account's current password (`password` in the body): 400 without it, 401 when it is wrong. The old address is told when a change is requested and when it completes | The original changed the sign-in address with an access token alone, so a borrowed token was enough to take the account over. **Client change:** ask for the password in the change-address screen. A notice that cannot be sent is a security event (`EMAIL_CHANGE_NOTICE_FAILED`) and does not block the change. |
| Wrong one-time codes are counted separately from wrong passwords, and only a correct code clears that count. An address is also locked for 15 minutes after 50 failures in 15 minutes, whatever succeeds in between | In the original one successful sign-in reset the count, so a caller with an account of their own could keep guessing somebody else's code. |
| E-mail delivery calls Resend with `net/http`; the address and the code are never logged | Drops a vendor SDK and its dependency tree. `RESEND_API_KEY` and `RESEND_FROM_EMAIL` are required. |
| All logging goes through `internal/logsafe`: CR/LF stripped from every argument | Log injection (CodeQL). The original logged request values unfiltered. |
| Security events go through the kit's auditor (a JSON line per event); CloudWatch shipping is dropped | The kit has no CloudWatch client. The container's log driver (awslogs) does the shipping; `CLOUDWATCH_LOG_GROUP` is read only to refuse the unsafe combination above. |
| MongoDB is required | The original fell back to memory when `MONGO_URI` was unset. |
| Database name from `MONGO_DATABASE` (not `AUTH_MONGO_DATABASE`) | The kit's convention. The default would be `auth_service`, an empty database: set `MONGO_DATABASE=auth_db` (the overlay does). |
| Ops commands `cmd/onboard-reviewer`, `cmd/approve-kyc`, `cmd/encrypt-documents` are not ported | They are one-off tools, not part of the service; they keep working against the same database from the original repository. |
| OTP cleanup stops with the service (`StartOTPCleanup(ctx, ...)`) | The original's goroutine could not be stopped; tests and shutdown leaked it. |
| Probes and metrics are the kit's (`/healthz`, `/readyz`, `/metrics`) | `GET /health` stays for saas-core's tooling. |

## Migration notes

- **Order matters.** Tokens issued by the port are Ed25519: every other service must verify them with
  `JWT_PUBLIC_KEYS` (the original services already read it) or `JWT_JWKS_URL`
  (`https://auth-service:<port>/internal/jwks`). If production still signs HS256 with `JWT_SECRET`,
  switch the original auth-service to Ed25519 (`JWT_SIGNING_KEYS`) first and roll the port in after.
- **The shared token is still needed while user-service is the original.** The port calls user-service
  (paid-tier check) and, through the audit fan-out, chat, notification and the gateway. The original
  user-service checks `X-Internal-Token`; the kit refuses `INTERNAL_SERVICE_TOKEN`, so the port reads it
  as `LEGACY_INTERNAL_TOKEN` (off by default) and sends it as `X-Internal-Token` to its peers. Remove it
  once those services are ported ([#143](https://github.com/omarmaarouf18/weft/issues/143)).
- **Callers that are still the original services** keep working: they present their own certificate
  (the port checks its name against `INTERNAL_CALLERS`) and the `X-Internal-Token` they also send is
  ignored.
- The api-gateway port verifies reviewers at `/internal/reviewer/verify`. The original gateway, and the
  port while it has `LEGACY_INTERNAL_TOKEN` set, call `/auth/reviewer/verify`: the port accepts the
  gateway's certificate there only together with the shared token, and only while its own
  `LEGACY_INTERNAL_TOKEN` is set. Unset it in both once every service runs on weft.
- Blank `GATEWAY_SECRET`, `INTERNAL_SERVICE_TOKEN`, `JWT_SECRET` for the port itself (the kit stops
  at startup if they are set). The overlay does.
- Certificates: `GATEWAY_IDENTITY=api-gateway`, `TLS_CERT_PATH`/`TLS_KEY_PATH`/`TLS_CA_PATH` as before.
- **Storage user:** run the container as `user: "100:101"`. The original image's `appuser` owns the
  existing volume; the weft image's default user (65532) cannot write it and every KYB/KYE upload answers
  500. The overlay does this, and gives a fresh volume to the same user. A rollback needs no `chown`.
- Documents: mount the same volume. `STORAGE_BASE_DIR` is where the encrypted files are, `STORAGE_BASE_URL`
  the prefix of the signed links (default `/api/v1`, as before).
- `RESTORE_KEY_RP_ID` and `RESTORE_KEY_ORIGINS` have the original's names and values. The domain can
  never change: the keys on users' devices are tied to it.
- Account deletion needs the account-erase routes of the user, notification and chat ports (or of the
  original services). While one is missing the account stays closed and the erase is tried every hour.
- Image: release builds publish `ghcr.io/omarmaarouf18/weft-saas-auth`
  (`.github/workflows/images.yml`).
- Memory in production: the port's runtime memory has not been measured (no Docker in the session that
  wrote it); run the benchmark (`bench/saas-core`) before pinning a limit.
- `-check-env` validates the service's own variables too (`service.WithConfigCheck`): it refuses what
  start-up refuses, without connecting to anything. It needs the variables and the certificate files
  the container really gets, so run it as `docker compose run --rm --no-deps auth-service -check-env`;
  saas-core's CD pre-flight passes placeholder certificate paths, which the kit refuses (it reads the files).

## Stability evidence

- `go test -race ./...` in `ports/saas-auth` against a real MongoDB 8 (`TEST_MONGO_URI`): all
  packages pass: handlers, store, models, otp, otpcrypto, docstorage, logsafe and the service wiring.
  The original's 36 handler test files are kept, adapted to the new identity model (certificates
  instead of shared tokens) and to the kit's token manager and limiters.
- New tests: the service wiring (`main_test.go`: configuration refusals, `/health`, `/`, the JWKS route,
  and a certificate matrix over the real mux: no certificate, a stranger, the gateway, an internal
  service, the console; spoofed `X-Internal-Token`/`X-Gateway-Secret`/`X-Gateway-Identity` headers are
  not an identity; an oversized body is refused), the limiters (`limiter_test.go`: lockout and restart,
  the global ceiling, fail closed on a missing or failing store; `limiter_outage_test.go`: every
  endpoint that asks a limiter answers 503 when its store is down) and the client-address rule (believed
  only from the gateway certificate).
- Tests that need MongoDB skip without `TEST_MONGO_URI`; CI's Gate job has `mongo:7`, so every test
  runs there.
- saas-core's e2e suite passes on its staging stack (real gateway, Caddy, MongoDB 7, Redis 7, mutual TLS)
  with this port alone and with all five ports together: every one of the 191 tests and subtests the
  original stack passes. One helper of the suite was adapted: `FlushReviewerRateLimits` must also clear
  `ratelimit:*:auth:reviewer*`, the port's names for the reviewer lockout keys.
- Not covered here: the Resend call against the real service.

## Staging test against the real saas-core stack

`ports/saas-auth/staging/docker-compose.weft.yml` swaps the original auth-service for this port in
saas-core's staging stack, with the legacy token filled from the stack's own `INTERNAL_SERVICE_TOKEN`:

```sh
OVERLAYS="$PWD/ports/saas-chat/staging/docker-compose.weft.yml $PWD/ports/saas-notification/staging/docker-compose.weft.yml $PWD/ports/saas-gateway/staging/docker-compose.weft.yml $PWD/ports/saas-auth/staging/docker-compose.weft.yml" \
  bash bench/saas-core/run.sh weft
```

The stack must sign with Ed25519 (`JWT_SIGNING_KEYS` and `JWT_PUBLIC_KEYS` set in its environment).

## What it exposed in weft

Findings from writing this port (nothing was changed in the kit for it):

1. **No limiter with the "N failures → lockout → count restarts" shape and a global ceiling** ([#145](https://github.com/omarmaarouf18/weft/issues/145)). The port
   builds the reviewer limiter on `ratelimit.Store` directly (about 100 lines in `limiter.go`).
2. **Peer allow-lists per route are hand-rolled** ([#146](https://github.com/omarmaarouf18/weft/issues/146)). `ServicesOnly(allow...)` works for one route; the
   port also needs "this certificate, or that one, depending on a configurable list, and
   an extra header on top" and writes `requireInternal` itself.
3. **The gateway certificate stands for both public traffic and the gateway's own calls** ([#147](https://github.com/omarmaarouf18/weft/issues/147)), so a route
   that only the gateway may call needs a path of its own (`/internal/reviewer/verify`).
4. **`svcclient` with a negative `MaxRetries` makes a GET or HEAD return `(nil, nil)`** ([#148](https://github.com/omarmaarouf18/weft/issues/148)) (no attempt is made: `maxAttempts` is 0), a nil response with no error. It panicked a test that tried to turn retries off.
5. **Outbound legacy headers have no home.** A service that must talk to a not-yet-ported peer needs
   a header the kit does not send ([#143](https://github.com/omarmaarouf18/weft/issues/143)).
6. **Documents**: the encrypted, signed-URL file store is a copy of saas-core's, not a kit capability
   (see [#137](https://github.com/omarmaarouf18/weft/issues/137)).
