# Port report: saas-core chat-service on weft

The first real service rebuilt on weft, to measure two things: whether the framework holds a
production service without workarounds, and how much cleaner the result is.

Code: [`ports/saas-chat`](../../ports/saas-chat). Original: `saas-core/services/chat-service`.

## Size

| | Original | weft port | Change |
|---|---|---|---|
| Production Go lines | 3,572 | 1,826 | **−49 %** |
| Files | 11 | 8 | |
| Test lines | 5,819 | 827 | (behaviour-level tests, see below) |
| Hand-written infrastructure (hub, config loading, TLS, clients, rate-limit wiring, main loop) | ~1,100 lines | 0 (kit) | |

What moved to the kit: the WebSocket hub and its Redis fan-out (`kit/ws`), configuration and
fail-fast validation (`kit/service`, `kit/config`), mTLS servers and clients (`kit/tlsx`,
`kit/svcclient`), retries and circuit breakers (inside `kit/svcclient`), JWT verification and
revocation (`kit/auth/jwt`), caller checks by mTLS certificate (`kit/auth`), security events
(`httpx.Auditor`), probes, metrics and graceful shutdown.

## Contract kept

- Same routes and aliases, request and response JSON, error bodies and status codes, except the
  intentional changes below.
- Same MongoDB collections and fields (`messages` with `timestamp`, `complaint_tickets`,
  `support_agents` with digest tokens and the legacy plaintext fallback, `admin_audit`), so it runs on
  the existing database.
- Same upstream calls: `GET /auth/user?id=`, `GET /auth/reviewer/verify`, `GET /users/jobs/get?id=`,
  `POST /notifications/send` (same payloads and `params` for the push templates).
- Same WebSocket protocol (`subscribe` / `unsubscribe` / `message` frames, `subscribed`,
  `unsubscribed`, `error`, message and `location_update` frames) and the `kyc-console-auth`
  subprotocol for the browser console.
- Same rate limits and Redis key prefixes (`chat`, `chat:ws`, `chat:wssub`, `chat:wsmsg`).

## Intentional changes

| Change | Why |
|---|---|
| JWT-shaped tokens are only ever user tokens | The original asked auth-service whether every user token was a reviewer token: one extra network call per connection and request. Reviewer and agent tokens are opaque 64-hex strings, so the shape decides. |
| Inactive users are refused everywhere | The original refused them on the socket and history but let them upload and view attachments (its caller resolution accepted a valid JWT when auth-service said "inactive" or was down). auth-service answers 200 with `is_active: false` for a frozen or suspended account; the port reads that field. |
| Auth or user-service outage answers 503 | The original turned some outages into 403 ("invalid token") when a reviewer lookup failed first, and a missing job into 503. Now: outage → 503, missing job → not allowed. |
| An outage of the limiter store answers 503 with `Retry-After`; on an open socket the error frame is `service_unavailable` | The original answered 429, or a `rate_limited` frame, which blames the client. The request or frame is still denied. |
| Foreign tickets answer 404 on upload | Missing and foreign tickets look the same (rule 11 of AGENTS.md). |
| Attachment keys are UUIDs; name and type live in the signed link | The original built storage keys from the uploaded file name and wrote it unescaped into `Content-Disposition` (header injection). The kit storage requires UUID keys; the name is encoded with `mime.FormatMediaType`. |
| Attachment links are HMAC-signed by the service | The kit storage (from elmetr) has no signed URLs; signing is 60 lines in `attachments.go`, keyed by `ATTACHMENT_SIGNING_SECRET`. |
| Allowed origins come only from `ALLOWED_ORIGIN` | The original always allowed `http://localhost:3000` and `https://kyc.logiclinkeg.tech` in code, and accepted `*`. Put those origins in the variable. |
| Revoked users are dropped by event, not by polling | The original checked Redis for every connection on each ping. `kit/ws` closes connections when auth publishes `ACCOUNT_SUSPENDED` / `SESSION_REVOKED`, at once and on every instance. |
| Internal and admin routes check the caller's certificate, not a shared token | ADR 0010 removed `INTERNAL_SERVICE_TOKEN`. Each route allows one saas-core certificate: `reviewer-console` for `/chat/admin/*`, `user-service` for `broadcast-location` and `overview-stats`, `auth-service` for `admin-audit` and `account/erase`. Any other certificate, `api-gateway` included, gets 403, and a request without one 401. |
| User tokens are Ed25519 only | The port verifies EdDSA tokens with `JWT_PUBLIC_KEYS` (or `JWT_JWKS_URL`). saas-core's auth-service must sign with Ed25519 before the switch; HS256 tokens are refused. |
| A ticket's `context_id` is free text (#77) | The original accepted only `^[a-zA-Z0-9_\-.:]{1,64}$`, but the saas-core app sends the subject and description there (`Job #<id> - <subject>: <description>`), so every ticket from the app got 400 `invalid_context_id`, in production since 2026-10-29. Now: up to 1000 characters, line breaks and tabs become spaces, other control characters and invalid UTF-8 are still refused. |
| Console staff levels (saas-core ADR-0033) | auth-service answers a reviewer check with `role`: `support`, `manager` or `admin`; a missing or unknown one counts as support. Support resolves only a ticket assigned to them; anyone else's or a pending one answers 403 `insufficient_role` with `required_role`. `GET /chat/internal/admin-audit` takes `actor_id` more than once. saas-core's `services/chat-service` has the same rules. **Release the saas-core auth-service that sends `role` first**: until then every reviewer is support here. |
| Ticket transfer (saas-core ADR-0033) | `POST /chat/admin/tickets/transfer` `{"ticket_id","assignee_id","reason"}`, managers only, gives an open ticket to a staff member. The assignee is checked against auth-service's `GET /admin/staff` with the manager's own token; until auth-service serves that route the answer is 503. The previous assignee's sockets are closed on every instance, and joining the ticket again is refused. saas-core's `services/chat-service` answers the same. |
| Custom console roles (saas-core ADR-0033) | A reviewer check can also answer `role` `custom` with `permissions`. Such a reviewer lists tickets with `tickets.view`, accepts, replies and resolves their own with `tickets.reply`, and transfers or resolves any with `tickets.manage`; without `tickets.reply` they cannot join the chat or be given a ticket. A refusal also names `required_permission`. **Release this before the first custom role is made**: an older image counts such a reviewer as support. |
| Frames are sent one per WebSocket message | The original sometimes joined queued messages with `\n` in one frame. Clients that split on newlines still work. |

## Migration notes

- Tokens: auth-service signs with `JWT_SIGNING_KEYS` (Ed25519, `kid:base64(seed)`), the port gets
  the public halves in `JWT_PUBLIC_KEYS`. `JWT_SECRET`, `INTERNAL_SERVICE_TOKEN` and a non-EdDSA
  `JWT_ALGORITHM` stop the port at startup, so blank them for it.
- Certificates: set `GATEWAY_IDENTITY=api-gateway` (saas-core's gateway certificate name). The
  port's own calls to auth, user and notification use the `chat-service` certificate and no
  internal token, so those services must accept that certificate on `/auth/user`,
  `/auth/reviewer/verify`, `/users/jobs/get` and `/notifications/send`.
- The port does not use `BehindGateway`: the reviewer console's backend calls the public chat
  routes (`/chat/ws`, `/chat/history`, `/chat/tickets/...`, `/chat/attachments/view`) directly,
  as it did with the original. Those routes authenticate the user or reviewer token instead.
- `-check-env` validates the service's own variables too (`service.WithConfigCheck`): it refuses what
  start-up refuses, without connecting to anything. It needs the variables and the certificate files
  the container really gets, so run it as `docker compose run --rm --no-deps chat-service -check-env`;
  saas-core's CD pre-flight passes placeholder certificate paths, which the kit refuses (it reads the files).
- The published development `DOCUMENT_ENCRYPTION_KEY` (saas-core's `.env.example`) is refused outside
  dev, in `ATTACHMENT_ENCRYPTION_KEY` too, as the auth and user ports do. Check the deployed key
  before updating the image: attachments written with that key need re-encrypting under a new one.
- Image: release builds publish `ghcr.io/omarmaarouf18/weft-saas-chat` (`.github/workflows/images.yml`).
  saas-core's production compose pins a tag of it.
- Database name: set `MONGO_DATABASE` (the original read `MONGO_INITDB_DATABASE`, default
  `chat_db`). Service URLs and other variables keep their names.
- Attachments uploaded by the original service use its storage format and cannot be opened by the
  port. Keep the original running for `/chat/attachments/view` links until they expire (24 h), or
  re-encrypt the files.
- Redis fan-out channels changed (`chat:ws:*`), so do not run old and new instances side by side;
  switch all at once.

- Reviewer checks send the end client's address to auth-service in `X-Console-Client-IP`, so its
  lockout after refused reviewer tokens covers the client that sent them and not every reviewer
  using the chat. The address is the first `X-Forwarded-For` entry, which saas-core's gateway sets;
  a client's own `X-Console-Client-IP` counts only from the `reviewer-console` certificate.
  auth-service has to accept the header from the `chat-service` certificate; an older one ignores it.

## Stability evidence

- `go test -race`: socket authentication (users, agents, reviewers, inactive users, outages,
  origin policy, subprotocol), job chat end to end, history, location fan-out, the whole ticket
  lifecycle with notifications and audit, attachments (types, access, tampered links, hostile names).
- Store contract test: the same assertions run on the in-memory store and on MongoDB (CI).
- The kit change it needed (`ws.Options.Subprotocols`) is additive and tested in `kit/ws`.

## Staging test against the real saas-core stack

`ports/saas-chat/staging/` runs saas-core's staging stack (gateway, auth, user, notification,
reviewer console, Mongo, Redis, Caddy, mTLS between every service) and its full e2e suite twice:
with the original chat-service, then with this port swapped in under the same hostname and port.
It prints the tests whose result changed, so failures the original also has are not blamed on
the port.

```sh
# on a machine with Docker (Compose >= 2.24.4) and Go; saas-core at ~/Projects/saas-core/core
bash ports/saas-chat/staging/run.sh                 # baseline + weft, then the diff
E2E_RUN='Chat|Ticket|CUJ_F|Security' bash ports/saas-chat/staging/run.sh weft
KEEP_UP=1 bash ports/saas-chat/staging/run.sh weft  # leave the stack up to poke at
```

Results, the raw `go test -json` output and the chat-service logs land in `./staging-results/`.

Trying it by hand from the app on Genymotion and the reviewer console:

```sh
KEEP_UP=1 bash ports/saas-chat/staging/run.sh weft
adb reverse tcp:8088 tcp:8088      # Caddy listens on 127.0.0.1 only
cd ~/Projects/saas-core/core/frontend
flutter run --flavor customer --dart-define=APP_CLIENT=customer \
  --dart-define=API_BASE_URL=http://localhost:8088/api/v1
# reviewer console: http://localhost:8091
```

The overlay sets `ALLOWED_ORIGIN` to the local clients' origins (`WEFT_CHAT_ORIGINS` overrides it),
because the kit matches origins exactly and staging's `*` would refuse the app's
`Origin: http://localhost:3000`.
The overlay verifies Ed25519 tokens with `JWT_PUBLIC_KEYS` from `.env.staging`, blanks the
removed `JWT_SECRET` and `INTERNAL_SERVICE_TOKEN` the base file passes, and sets
`GATEWAY_IDENTITY=api-gateway`. It needs a saas-core checkout whose auth-service signs Ed25519.
The overlay keeps the database (`MONGO_DATABASE` = the old `MONGO_INITDB_DATABASE`) and uses a
new attachments volume.

Contract details found while preparing it, now pinned by `TestTicketBadTokenStatus`: an invalid
user token is 403 on `POST /chat/tickets` and 401 on `GET /chat/tickets/mine`, as in the original.

The suite passes with this port except `Item_9b_-_Ticket_Context_Hygiene`, which expects the original's
identifier-only `context_id`. The port accepts free text on purpose (the app sends the ticket's subject)
and refuses control characters.

## Production soak (#40)

#40 asks for days of real traffic in a production-like staging. The port went further: it serves
saas-core's production traffic. Production ran `sha-b1088a1` from 2026-12-26 13:14 UTC and runs
`sha-02299f5` since 2026-12-28 18:09 UTC (the deploy repository's history). The table is the record of the
first image.

| | |
|---|---|
| Image | `ghcr.io/omarmaarouf18/weft-saas-chat:sha-c01e05a`, built from weft `c01e05a` (2026-12-10, dev after #78) |
| Pinned in saas-core's production compose | first on 2026-12-10 15:23 UTC, this tag from 2026-12-10 19:46 UTC to 2026-12-26 13:14 UTC (the deploy repository's history) |
| Running | about two days by 2026-12-13, by the owner's account; the exact start and any restarts are not recorded |
| Traffic shape | not recorded |
| Incidents | none reported by the owner by 2026-12-13; logs and metrics not yet reviewed |

Still open before #40 can close:

- Record the traffic shape and look at the logs and metrics for errors, restarts and memory.
- Run the release candidate there. `c01e05a`, the image this soak covers, predates later kit changes that the port runs on:
  15-minute access tokens with revocation checked in one store request, fail-closed revocation
  (#46), a production start refused without an event bus, the API shrink before the freeze, the
  Go 1.26.12 security bump and the frozen environment contract (#16). The soak does not yet cover
  the code v1.0.0 will ship; `b1088a1` and `02299f5` include those changes, and their days in
  production start on 2026-12-26.

## Verdict

The framework carried a real service without a workaround. The one missing capability (WebSocket
subprotocols) was a small, generic kit option. The service code is now only business rules:
who may see a channel, how tickets move, what a notification says.
