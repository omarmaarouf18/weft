# Port report: saas-core notification-service on weft

The second service rebuilt on weft, after [`saas-chat`](saas-chat.md), as a normal port on the kit
(the ready `services/notification` is not grown, by the owner's decision).

Code: [`ports/saas-notification`](../../ports/saas-notification). Original:
`saas-core/services/notification-service`.

## Size

Counted the same way on both sides (`wc -l` over `*.go`, tests apart).

| | Original | weft port | Change |
|---|---|---|---|
| Production Go lines | 4,528 | 3,900 | −14 % |
| Test lines | 7,202 | 1,863 | (behaviour-level tests, see below) |
| Binary, as the Dockerfile builds it (`-trimpath -ldflags="-s -w"`) | 14.1 MiB | 14.3 MiB (gRPC and OpenTelemetry are opt-in drivers, not linked) | |
| Packages linked | 390 | 327 | |

The saving is smaller than the chat port's (−49 %) on purpose: about 1,700 lines (without the new in-memory twin) are business
logic that the port keeps byte for byte, not infrastructure: the FCM client and its OAuth token
source (`internal/fcm`, 656), the AR/EN push templates (`internal/templates`, 310) and the
MongoDB store with its queries and indexes (`internal/store`, 1,084 with the new in-memory twin).
What moved to the kit: the Redis pub/sub client, TLS and mTLS servers and clients, retries and
breakers toward auth-service, JWT verification and revocation, configuration loading, rate-limit
Redis plumbing, security-event shipping, probes, metrics and graceful shutdown.

## Contract kept

- Same routes (including the aliases `/admin/notifications/*` and `/notifications/admin/*`),
  request and response JSON, error bodies and status codes, except the changes below.
- Same SSE protocol: `event: connected` with `{"client_id","role"}`, then
  `event: notification` with the client-safe JSON (`event_type`, `texts`, `params`), no routing
  metadata. Each notification carries an `id`; a client that reconnects with `Last-Event-ID` first gets
  the unread notifications it missed, up to 100.
- Same MongoDB collections and indexes (`notifications` with the 30-day TTL, `admin_notification_sends`
  with the partial unique idempotency key, `admin_audit`), so it runs on the existing database.
- Same Redis channels (`notify:global`, `notify:tenant:<id>`, `account:events`) and the same envelope
  (`origin_instance_id` + `notification`, bare notifications still accepted), so old and new
  instances can run side by side during a rollout. Same limiter keys and limits (`notification`
  300/min per IP, `notification:stream` 30/min per tenant, `notification:admin:send` 5/hour per
  reviewer) and the same 5 concurrent streams per tenant.
- Same upstream calls to auth-service: `GET /auth/user?id=`, `GET /auth/reviewer/verify`,
  `POST /auth/internal/audience-lookup`, `POST /auth/internal/device-token/unregister`. The reviewer
  check carries the reviewer's address in `X-Console-Client-IP`.
- Same push behaviour: device tokens with their locale, template text per language, the data
  payload allow-list (`variant`, `ticket_id`, `deep_link`), stale token cleanup, FCM key from
  `FCM_SERVICE_ACCOUNT_JSON`, `FCM_CREDENTIALS_JSON` or `FCM_SERVICE_ACCOUNT_JSON_B64`, relay mode
  (`FCM_ENDPOINT_URL`).

## Intentional changes

| Change | Why |
|---|---|
| Internal and admin routes check the caller's certificate, not `X-Internal-Token` | ADR 0010 removed `INTERNAL_SERVICE_TOKEN`. Each route allows only its saas-core callers (first DNS SAN): `POST /notifications/send` ← `auth-service`, `user-service`, `chat-service`; `broadcast/job-alert` and `internal/by-job` ← `user-service`; `internal/admin-audit` and `internal/account/erase` ← `auth-service`; `/admin/notifications/*` and `/notifications/admin/*` ← `reviewer-console` (plus the reviewer token). Any other certificate, `api-gateway` included, gets 403, and a request without one 401. |
| MongoDB and Redis are required | The original started without them ("running without notification persistence", "single-instance local hub mode"). A production service that silently loses history or fan-out is worse than one that does not start, so the port refuses to start outside dev, like every kit service. The `storeUsable` reflection guard for a typed-nil store is gone with the optional store. |
| Auth-service outage or a 5xx answers 503 | The original turned a non-200 from auth-service into 403 "invalid or inactive token" (stream) or 401 (history), so clients saw "log in again" during an outage. A 404, 401 or 403 from auth-service still means an unknown or inactive user. |
| Admin routes answer 503 when auth-service cannot verify the reviewer | The original answered 401 for every failure, an outage included. An invalid reviewer token is still 401. |
| An active user is cached for 5 seconds | Reconnect storms (every client reconnects after a deploy) cost one auth-service call per user instead of one per connection. Suspension takes effect within 5 seconds for new requests, at once for open streams (`account:events`). |
| Open streams re-check the token's revocation on each 15-second heartbeat | The original checked only the per-user "invalidated before" marker; the port runs the kit's full check (token denylist, session, per-user marker), and fails closed when the store cannot answer: the stream ends and the client reconnects. |
| Limiters fail closed with 503 and `Retry-After`, when Redis is missing and when it fails | The original did so only when Redis was missing and answered 429 when a call to it failed. |
| Revocation, JWT keys: Ed25519 only | The port verifies EdDSA tokens with `JWT_PUBLIC_KEYS` (or `JWT_JWKS_URL`). saas-core's auth-service must sign with Ed25519 before the switch; HS256 tokens are refused. The revocation markers in Redis keep their keys (`jwt:invalidated_before:`, `jwt:denylist:`, `jwt:sid:`), so the original auth-service's revocations are honoured. |
| `ALLOWED_ORIGIN` is a list of exact origins | The original echoed one configured value (default `http://localhost:3000`, staging `*`) on the stream. The port echoes the request's `Origin` only when it is in the list. Non-browser clients (the mobile app) are unaffected. |
| Method mismatches answer the mux's 405 | The original wrote `{"error":"use POST"}` itself. |
| `GET /health` is `GET /healthz` and `/readyz`, with the container flag `-healthcheck` | The kit's probes. They do not report `active_clients` or the breaker stats. Nothing in saas-core's compose or code polls `/health` of this service. |
| `FCM_ENDPOINT_URL` relay calls carry no `X-Internal-Token` | The token is gone (ADR 0010); the relay must accept the service's mTLS identity or no auth. |
| Push dispatch is bounded to 16 at a time | The original started one goroutine per broadcast, so an admin fan-out to 10,000 users opened 10,000 FCM connections at once. |

## Migration notes

- `-check-env` validates the service's own variables too (`service.WithConfigCheck`): it refuses what
  start-up refuses, without connecting to anything. An unusable FCM key is not refused: it turns push
  off. It needs the variables and the certificate files
  the container really gets, so run it as `docker compose run --rm --no-deps notification-service -check-env`;
  saas-core's CD pre-flight passes placeholder certificate paths, which the kit refuses (it reads the files).
- Tokens: auth-service signs with `JWT_SIGNING_KEYS` (Ed25519); the port gets the public halves in
  `JWT_PUBLIC_KEYS`. `JWT_SECRET`, `INTERNAL_SERVICE_TOKEN` and a non-EdDSA `JWT_ALGORITHM` stop the
  port at startup, so blank them for it.
- Certificates: set `GATEWAY_IDENTITY=api-gateway`. The port's own calls to auth-service use the
  `notification-service` certificate. The original auth-service does not know that certificate: it
  recognises its internal callers by `X-Internal-Token` (the chat-service certificate is the only
  one it accepts), so while auth-service is still the original, set `LEGACY_INTERNAL_TOKEN` to its
  `INTERNAL_SERVICE_TOKEN` and the port sends it on every call to auth-service (`/auth/user`,
  `/auth/reviewer/verify`, `/auth/internal/audience-lookup`,
  `/auth/internal/device-token/unregister`). Without it every stream and history call answers
  403/401 because auth-service takes the user lookup for an end-user call. Unset it once
  auth-service runs on weft (#143). The callers above must reach notification with their own
  certificates (they already do over mTLS).
- Image: release builds publish `ghcr.io/omarmaarouf18/weft-saas-notification`
  (`.github/workflows/images.yml`).
- Database name: set `MONGO_DATABASE` (the original read `NOTIFICATION_MONGO_DATABASE`, else
  `MONGO_INITDB_DATABASE`, default `notification_db`). Service URLs and the FCM variables keep their
  names. `PORT`, `TLS_*`, `REDIS_URI`, `MONGO_URI` are the kit's own.
- Memory in production: the original runs under `mem_limit: 32m`, `GOMEMLIMIT=25MiB`. The port's
  runtime memory has not been measured yet (no Docker in the session that wrote it); run the
  benchmark (`bench/saas-core`) before pinning it with that limit.

## Stability evidence

- `go test -race`: SSE delivery with recipient, tenant, role and global scoping; connected event;
  no routing metadata on the wire; stream errors (400, 403, 503, per-tenant cap 429); revocation and
  `ACCOUNT_SUSPENDED` end open streams; history, read, read-all, dismiss, dismiss-all; the
  authentication messages clients rely on; send validation; job alert and by-job; the whole admin
  send flow (validation, deep links, dry run, confirmation, idempotent replay, fan-out, per-reviewer
  limit, audit trail); two instances sharing pub/sub without duplicates and with a bare publisher;
  push by locale with template text, stale token cleanup and the data allow-list; the certificate
  matrix of every internal and admin route.
- Store contract test: the same assertions run on the in-memory store and on MongoDB when
  `TEST_MONGO_URI` is set (CI has `mongo:7`). **Not run in the session that wrote the port** (no
  MongoDB there): CI is the first run on MongoDB.
- saas-core's e2e suite passes unchanged on its staging stack (real gateway, Caddy, MongoDB 7, Redis 7,
  mutual TLS) with this port next to the original services: every one of the 191 tests and subtests the
  original stack passes. It also passes with all five ports together.
- Not covered here: saas-core's e2e tests that build and start the original notification binary
  (`push_fcm_oauth_test.go`, `push_l10n_test.go`) test the original, not the port. Their
  scenarios are covered by this port's push tests with a fake dispatcher and by the copied `fcm`
  and `templates` test files.

## Staging test against the real saas-core stack

`ports/saas-notification/staging/docker-compose.weft.yml` swaps the original notification-service
for this port in saas-core's staging stack, the way the chat overlay does. Combine both:

```sh
OVERLAYS="$PWD/ports/saas-chat/staging/docker-compose.weft.yml $PWD/ports/saas-notification/staging/docker-compose.weft.yml" \
  bash bench/saas-core/run.sh weft
```

`WEFT_NOTIFICATION_ORIGINS` overrides the allowed browser origins (default: the local app and
reviewer console).

## What it exposed in weft

Findings from writing this port, each a candidate for an additive change after rc.1 (nothing was
changed in the kit for this port):

1. **No SSE helper in the kit.** The stream loop (headers, flush after each event, per-client
   buffer with drop-on-slow, heartbeat, per-tenant cap, revocation re-check) is about 120 lines in
   `handlers.go` and `hub.go`. `kit/ws` has the fan-out and the dedupe of a sender's own message,
   but only for WebSocket. A `kit/sse` (or a transport-neutral hub under both) would make the next
   SSE service about 30 lines.
2. **Pub/sub echo.** `PubSub.Publish` also delivers to subscribers in the same process, so every
   fan-out user needs an origin id in the envelope to skip its own message. `kit/ws` does it inside;
   a service that fans out by itself repeats it.
3. **The `/auth/user` lookup and its short cache are copied between ports.** `saas-chat` and
   `saas-notification` both carry a 40-line TTL cache of "active user" and the same status
   mapping (404/403 → unauthenticated, anything else → 503). A kit helper over `svcclient`
   (an active-user directory with a TTL) would remove both copies.
4. **Rate-limit boilerplate.** Every handler repeats "limiter says limited, or limiter has no store
   → 503". `RateLimiter.Decide` and `httpx.WriteDecision` now do this (#133), and the ports use them.
5. **JSON body decoding.** A 1 MiB-limited `json.Decoder` helper exists in both ports; the kit's
   `MaxBytes` already caps the body, so this is only a convenience (`httpx.DecodeJSON`).
6. **`config.Env` has no read for a secret that is not a password.** The FCM service-account JSON
   is a secret, but `Secret`/`OptionalSecret` apply the password strength rule, which makes no sense
   for it. Added since ([#135](https://github.com/omarmaarouf18/weft/issues/135)): the port reads it
   with `Env.OptionalBlob`, which registers it for `Env.Redact`.
7. **Token in the query string.** `httpx.BearerToken` documents the query token as deprecated, but
   `EventSource` cannot set headers, so SSE clients need it. The port reads it only on the stream
   route (the kit's request log omits the query string). A decision for the SSE helper in 1.
8. **Mux 405s are plain text.** Clients that parse JSON errors on a wrong method get text; a kit
   option to answer 405 as `{"error": ...}` would keep contracts like this one.
9. **Binary size.** Handled: gRPC is the opt-in `drivers/grpc`, so this port links neither gRPC
   nor OpenTelemetry and builds to 14.3 MiB with no build tag (original: 14.1 MiB).
