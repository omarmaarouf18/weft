# State and backups

Where data lives in a weft deployment, what happens when a store is lost, and what you must back up.
This guide covers the framework (`kit/`, `drivers/redis`, `drivers/mongo`), the ready services
(`services/gateway`, `services/auth`, `services/notification`) and the reference example
(`examples/orders`). The `ports/` services are summarised at the end.

The key layouts and collection shapes below are part of the v1 compatibility surface: see
[COMPATIBILITY.md](COMPATIBILITY.md#26-redis-key-layouts-and-other-persisted-data). Backup
schedules, retention and recovery targets (RPO/RTO) depend on your deployment and are not prescribed
here.

## Where data lives

`drivers/redis` writes no presence keys and no built-in lock keys: WebSocket connection state lives
in each instance's memory (`kit/ws`), and `kv.SetNX` only exposes a primitive for services that
keep their own locks or idempotency keys. When wired through `redis.New(...)`, `kv.Store` uses an
empty key prefix, so keys are stored verbatim; a caller building `redis.NewKV(rdb, prefix)` adds
its own prefix.

`drivers/mongo` puts each service in `MONGO_DATABASE` (default: the service name with `-` replaced
by `_`). `kit/storage` stores encrypted files on local disk only; weft ships no object-storage
driver (S3, GCS, etc.), so if your deployment uses one, apply your provider's versioning and backup
controls.

| Store | Key pattern or collection | Owner | What it holds | Lifetime (TTL or cap) | Safe to lose? | Backup advice |
|---|---|---|---|---|---|---|
| Redis (stream) | `bus:<topic>` (prefix defaults to `bus:`) | Services using `s.Bus` (`auth` publishes `users.created`; `notification` consumes `notifications.send`) | Durable event entries (`d`, `k`, `h`, `t`) and consumer groups (named after each service; idle consumers with 0 pending swept after 1 h) | No time TTL; capped at about `MaxLen` entries (default `100000`, `redis.BusMaxLen`) | **No** while unread or pending events matter (lost unless producer has an outbox) | Enable Redis persistence (AOF; optionally RDB); size `BusMaxLen` for your longest consumer outage ([Bus retention](OPERATIONS.md#bus-retention)) |
| Redis (stream) | `bus:<topic>:dlq` | Consuming service's group via `drivers/redis` | Dead-lettered messages (original entry plus `id`, `g`, `r`, `a`) after `MaxDeliveries` (default 5) or `bus.Permanent` | No time TTL; capped at about `MaxLen` entries (default `100000`) | **No** until inspected, replayed or dropped | Same Redis persistence (AOF/RDB); alert on `bus_dead_letters` and drain with `weft dlq` ([Dead letters](OPERATIONS.md#dead-letters)) |
| Redis (KV) | `jwt:store_generation` | `kit/auth/jwt` (shared by `auth` and every verifier) | Unix second floor: tokens issued at or before it are rejected ([ADR 0011](adr/0011-revocation-store-generation-marker.md)) | None (permanent) | **Safe for security, disruptive for users**: absence signs everyone out | Keep on persistent Redis (AOF) with `maxmemory-policy noeviction`; after restoring an older snapshot, see [below](#restoring-a-redis-backup-older-than-the-current-mongodb-state) |
| Redis (KV) | `jwt:denylist:<jti>` | `kit/auth/jwt` (`RevokeToken`) | `"1"` marking one revoked access token | Until token `exp + 7d` (`RefreshWindow`) | **No** if lost alone (revoked token works again until `exp`); whole-store loss is caught by ADR 0011 | Redis AOF + `noeviction` + caught-up replica failover ([Checking the revocation store](OPERATIONS.md#checking-the-revocation-store)) |
| Redis (KV) | `jwt:sid:<sid>` | `kit/auth/jwt` (`RevokeSession`; `auth` on logout and refresh reuse) | `"1"` marking one revoked login session | At least 8 d (`24h + 7d`); in `services/auth`, `REFRESH_TTL + 1h` (default `721h`) | **No** if lost alone (same as `jwt:denylist:`) | Same as `jwt:denylist:` |
| Redis (KV) | `jwt:invalidated_before:<user_id>` | `kit/auth/jwt` (`RevokeAllUserTokens`; `auth` on `/internal/users/{id}/revoke` and `/role`) | Unix second; tokens of `user_id` issued at or before it are rejected | Same as `jwt:sid:` (at least 8 d; default `721h` in `services/auth`) | **No** if lost alone (same as `jwt:denylist:`) | Same as `jwt:denylist:` |
| Redis (KV) | `auth:revoked:<user_id>` | `services/auth` | Unix ms of `/internal/users/{id}/revoke`, checked during `POST /auth/refresh` | `REFRESH_TTL` (default `720h` / 30 d) | **No** if lost alone while pre-revocation refresh tokens live (see note below) | Same Redis AOF + `noeviction` |
| Redis (KV) | `auth:refresh:<sha256(token)>` | `services/auth` | Signed JSON session record (`u`, `s`, `c`, `m`, `i`, `h` MAC from `OTP_KEY`); raw token is never stored | `REFRESH_TTL` (default `720h` / 30 d) | **Yes, costs a sign-in**: active sessions end, account data is untouched | Redis AOF keeps sessions across restarts; do not restore stale snapshots (see below) |
| Redis (KV) | `auth:refresh-used:<sha256(token)>` | `services/auth` | Session id of a consumed legacy unsigned refresh token (not written for current signed tokens) | `REFRESH_TTL` (default `720h` / 30 d) | **Mostly yes** (only affects reuse detection for pre-signed legacy tokens) | Covered by Redis AOF; no separate backup needed |
| Redis (KV) | `auth:otp:<channel>:<dest>` | `services/auth` | JSON `{h, a}`: keyed HMAC-SHA256 of the 6-digit code (`OTP_KEY`) and failed attempt count | `OTP_TTL` (default `5m`, max `15m`) | **Yes** (user requests a new code) | None needed |
| Redis (strings) | `ratelimit:count:<prefix>:<key>` and `ratelimit:lockout:<prefix>:<key>` | `drivers/redis` (`Limits`), used by `gateway` (`gateway:ip:*`) and `auth` (`auth:otp:dest:*`, `auth:otp:ip:*`, `auth:otp:verify-ip:*`, `auth:otp:verify:*`, `auth:otp:attempts:*`) | Request counters, per-code attempt budgets, and active lockout flags (`"1"`); IPv6 clients are keyed by `/64` | Counter window (`1m`, `15m`, `24h`, or `OTP_TTL`); lockout `30s`–`5m` (or `OTP_TTL` for per-code attempts) | **Yes** (resets current budgets and active lockouts) | None needed |
| Redis (Pub/Sub) | `account:events`, `ws:<room>` (default prefix `ws:`) | `kit/auth/jwt` publishes `account:events`; `kit/ws` (`notification`) subscribes and fans out on `ws:*` | Transient live signals (`ACCOUNT_SUSPENDED`, `SESSION_REVOKED`, WebSocket broadcasts) | Not stored (at-most-once delivery) | **Yes** (nothing persisted) | Nothing to back up |
| MongoDB | `users` (default DB `auth`) | `services/auth` | Accounts (`_id`, `email`, `phone`, `role`, `created_at`) and transient outbox timestamp `created_event_due` | Permanent (`created_event_due` unset once `users.created` is published) | **No** | Regular backups (e.g. `mongodump` or snapshots) preserving unique sparse `email`/`phone` and sparse `created_event_due` indexes |
| MongoDB | `notifications` (default DB `notification`) | `services/notification` | User inbox items (`_id`, `user_id`, `title`, `body`, `data`, `read`, `created_at`) | 90 days (TTL index on `created_at`) | **Depends on deployment** (loses inbox history and read state; other services unaffected) | Include in MongoDB backups if inbox history matters to users |
| MongoDB | `orders` (default DB `orders`) | `examples/orders` (reference example) | Tenant-scoped orders (`_id`, `tenant_id`, `user_id`, `item`, `created_at`) | Permanent (removed on `users.deleted` event) | **No** | Back up your own services' MongoDB databases (e.g. `mongodump` or snapshots) |
| Local disk (`kit/storage`) | `<baseDir>/<uuid>` (temp `.upload-<random>.tmp` swept after 1 h at start) | Services using `kit/storage` (none of the three ready services; used by `ports/saas-chat`) | AES-256-GCM encrypted files (v1 single-key or v2 keyring header) keyed by canonical lowercase UUID | Permanent until deleted by the application | **No** (cannot be rebuilt from MongoDB; `kit/storage` has no listing API) | Back up the volume alongside the database holding the object UUIDs, and back up `DOCUMENT_ENCRYPTION_KEY` separately |

`services/gateway` owns no database collections and no KV or bus state: it connects to Redis with
`redis.Provide(redis.CapLimits)` for rate limiting only.

Note on `auth:revoked:<user_id>`: during `POST /auth/refresh`, `services/auth` checks the session
marker (`jwt:sid:`) through `jwt.CheckRevocation` and checks per-user revocation through
`auth:revoked:<user_id>` (not `jwt:invalidated_before:`). Evicting `auth:revoked:<user_id>` alone
while `auth:refresh:*` and `jwt:store_generation` survive would therefore allow a revoked user's
refresh token to mint new tokens. Running Redis with `maxmemory-policy noeviction` prevents partial
key loss for all revocation keys together.

## What happens if Redis is lost

Two failures behave differently: Redis being **unreachable** (an outage), and Redis coming back
**empty** (a flush, lost disk without persistence, or failover to an empty replica). Outage
fail-closed behaviour is tested in [OPERATIONS.md](OPERATIONS.md#outage-drills). Below is what
happens in both cases, and especially when Redis data is gone.

- **Sign-in (`services/auth`).** While Redis is unreachable, `POST /auth/otp/request` and
  `POST /auth/otp/verify` deny requests (429 from the fail-closed rate limiters, or 503 if `kv.Set`
  or `kv.Get` fails). If Redis comes back empty, pending one-time codes (`auth:otp:*`) are gone, so
  codes already sent answer 401 (`invalid_code`) and users request a new code; per-code attempt
  budgets and failed-code lockouts reset. New sign-ins work again without restarting `auth`: account
  records still live in MongoDB, and `jwt.Manager.Issue` writes a fresh `jwt:store_generation`
  marker (waiting up to one second once) before signing.
- **Tokens (access and refresh).** While Redis is unreachable, `RequireUser` answers 503 on every
  service and `POST /auth/refresh` answers 503 without consuming the client's refresh token. If
  Redis comes back empty, every existing access token is rejected with 401 (`ErrStoreReset`) and
  every refresh record (`auth:refresh:*`) is gone, so `POST /auth/refresh` also answers 401.
  Because `usedSession` sees `ErrTokenRevoked` from the new generation marker, those failed
  refreshes do not emit false `refresh_token_reuse` security events. Every user signs in again, and
  newly issued tokens work normally.
- **Revocation ([ADR 0011](adr/0011-revocation-store-generation-marker.md)).** All revocation
  markers (`jwt:denylist:*`, `jwt:sid:*`, `jwt:invalidated_before:*`, `auth:revoked:*`) live in
  Redis, alongside one permanent key `jwt:store_generation` storing a Unix second. When
  `jwt:store_generation` is missing after a flush or empty failover, the first verifier or issuer
  that notices waits out the current second, writes that second as the new floor, logs a warning,
  and rejects every token issued at or before it with 401. Total data loss therefore signs everyone
  out rather than resurrecting revoked tokens; however, ADR 0011 cannot detect *partial* key loss
  (eviction under memory pressure or promoting a lagging replica where `jwt:store_generation`
  survived), so Redis must run with AOF persistence and `maxmemory-policy noeviction`
  ([Checking the revocation store](OPERATIONS.md#checking-the-revocation-store)).
- **Rate limits and lockouts.** While Redis is unreachable, limiters fail closed: `services/gateway`
  and `services/auth` answer 429 with `Retry-After` (the `ports/` services answer 503). If Redis
  comes back empty, all rate-limit counters and lockouts start again from zero on the next request;
  no restart is needed.
- **Events not yet handled.** While Redis is unreachable, `Publish` returns an error instead of
  dropping silently, and consumers resume without loss once Redis returns. If Redis comes back
  empty, every unread or pending message in `bus:<topic>` and every entry in `bus:<topic>:dlq` is
  lost. Running consumers handle `NOGROUP` by recreating their stream and consumer group at `$`
  (new messages only) without a restart. The one built-in exception is `services/auth`'s
  `users.created` event: while `created_event_due` is still present on the MongoDB user document,
  auth's outbox publishes it once Redis is back. Events already marked announced in MongoDB, and
  events from services without an outbox (such as `notifications.send` or `examples/orders`'s
  `orders.created`), are not re-sent.
- **Live connections.** Redis Pub/Sub holds no state, and open WebSocket connections live in each
  service instance's memory (`kit/ws`). Losing Redis does not drop already-open sockets, and
  deliveries originating on the same instance still reach local sockets; cross-instance fan-out
  (`ws:*`) and revocation notices (`account:events`) are missed while Redis is disconnected. In
  `services/notification`, an open WebSocket is not re-checked against Redis on a timer, so a
  revocation missed during a Redis outage does not close that existing socket (new handshakes fail
  with 503 during the outage, or 401 after an empty restart until the user signs in again). Once
  Redis returns, subscriptions reconnect automatically (`TestOutagePubSubResubscribes`).

## What happens if MongoDB is lost

While MongoDB is unreachable, `/readyz` fails (503) and reads and writes fail within their
deadlines (`services/auth` cannot sign users in, look up `/auth/me`, refresh tokens, or change
roles; `services/notification` cannot store or list inbox items and its `notifications.send` bus
handler retries up to `MaxDeliveries` before dead-lettering).

If MongoDB data is permanently lost:

- **`services/auth` (`users`)**: all accounts, user UUIDs, email/phone bindings and roles are gone.
  Anyone who signs in again gets a brand-new user UUID (`FindOrCreate`), disconnected from any
  records held under their old UUID in other services.
- **`services/notification` (`notifications`)**: inbox history and read/unread state (up to 90 days)
  are gone; new notifications continue to work once the collection is recreated.
- **Your services (and `examples/orders`)**: all domain records are gone.

A MongoDB backup must include every service's database (`MONGO_DATABASE` for `auth`, `notification`,
and each of your services; standard `mongodump` or filesystem/volume snapshots) and preserve
collection indexes (or let the services recreate their indexes at start-up: `services/auth` and
`services/notification` call `Indexes().CreateMany` on start, though a unique index fails to build
if restored data contains duplicates). If you run services that also store files on disk
(`kit/storage`), back up those volumes alongside MongoDB.

### Restoring a MongoDB backup older than the current Redis state

Only statements supported by the code are listed here:

- **Users created after the backup** exist in Redis (`auth:refresh:*`, active tokens) but not in
  MongoDB `users`. `GET /auth/me` and `GET /internal/users/{id}` answer 404, and `POST /auth/refresh`
  answers 401 (leaving the refresh record in Redis). Access tokens already issued to those users
  keep passing `RequireUser` on other services until they expire (`ACCESS_TTL`, default `15m`) or
  are revoked, because other services check signatures and Redis markers rather than `auth`'s
  database. If those users sign in again by OTP, `FindOrCreate` creates a new account with a new
  UUID.
- **Role changes made after the backup** revert in MongoDB `users`. Tokens from before the change
  stay revoked in Redis; the next token minted from MongoDB carries the older role.
- **Outbox re-publishes (`users.created`).** Any user document that still had `created_event_due`
  set at backup time is published again by `services/auth`'s outbox worker once due; downstream
  consumers must deduplicate by `user_id` (the message key).
- **Notifications (`services/notification`).** Inbox items written after the backup are gone, and
  already-acknowledged `notifications.send` messages in Redis Streams will not be redelivered. Read
  flags set after the backup revert to unread. Replaying a message with `weft dlq replay`
  deduplicates on the deterministic `_id` (`messageID`).
- **Encrypted files (`kit/storage`), where used.** Files uploaded after the MongoDB backup become
  unreferenced on disk because the database records that hold their UUID keys are missing. (If a
  disk backup is older than MongoDB instead, database records point to missing keys that return
  `storage.ErrNotFound`.)

### Restoring a Redis backup older than the current MongoDB state

Restoring an older Redis RDB or AOF snapshot is **unsafe for revocation unless you end every
session**, because of how the code checks Redis:

- **Revoked tokens can come back to life.** If the restored snapshot already contains
  `jwt:store_generation`, `kit/auth/jwt` sees a valid marker and does not trigger ADR 0011. Any
  revocation marker written *after* the snapshot (`jwt:denylist:*`, `jwt:sid:*`,
  `jwt:invalidated_before:*`, `auth:revoked:*`) is missing, so logged-out, revoked, or
  role-changed tokens are accepted again until `ACCESS_TTL` expires (and old refresh tokens whose
  `auth:revoked:` marker disappeared can still refresh).
- **Sign everyone out before opening traffic.** Delete the generation marker: every access token and
  every refresh token issued before that second is then refused, also when its `auth:refresh:*` record
  came back with the snapshot.

  ```sh
  redis-cli DEL jwt:store_generation
  ```

  An auth build without WEFT-refresh-generation does not compare the age of a refresh token with the
  marker, so a restored record still gives its holder a new, valid access token, also when that user was
  revoked after the snapshot. There, stop `services/auth` and delete both:

  ```sh
  redis-cli --scan --pattern 'auth:refresh:*' | xargs -r redis-cli DEL
  redis-cli DEL jwt:store_generation
  ```

  Every user then signs in again, and refused refresh tokens are not reported as reuse.
- **Refresh tokens can either replay or trigger reuse detection.** A refresh token rotated *after*
  the snapshot still has its `auth:refresh:<sha256>` record in the snapshot and can be exchanged
  again. Conversely, a signed refresh token issued *after* the snapshot has no record in the
  snapshot; if `jwt:store_generation` was not reset, `POST /auth/refresh` treats that missing
  record as reuse of a consumed token (`usedSession`), revokes the whole session, and emits a
  `refresh_token_reuse` audit event.
- **Bus streams and dead letters.** Messages published after the snapshot are lost from
  `bus:<topic>` (except `users.created` for users whose MongoDB document still has
  `created_event_due` set), and dead letters added after the snapshot are lost. Messages published
  before the snapshot and acknowledged after it are pending again and will be redelivered; handlers
  must be idempotent.
- **Pending OTPs and rate limits.** Codes issued after the snapshot vanish (users request a new
  code); rate-limit counts and lockouts roll back to the snapshot.

## Secrets and keys that are state

Some secrets are not just credentials you can regenerate freely: losing or rotating them carelessly
invalidates active sessions, breaks service-to-service trust, or makes encrypted files permanently
unreadable. Store them in your secret manager (mounted via `NAME_FILE`; see
[configuration.md](configuration.md)) and back them up with access controls separate from the
datastores.

- **Token signing keys (`JWT_SIGNING_KEYS`)**: Ed25519 private keys held only by `services/auth`.
  Rotation steps and JWKS cache behaviour: [OPERATIONS.md — Rotating keys](OPERATIONS.md#rotating-keys)
  and [SECURITY.md — Tokens](SECURITY.md#tokens-servicesauth).
- **One-time code and refresh signing key (`OTP_KEY`)**: held by `services/auth` to HMAC pending
  codes and sign refresh tokens and stored refresh records. Changing or losing it invalidates
  pending codes and all active refresh tokens:
  [OPERATIONS.md — Rotating keys](OPERATIONS.md#rotating-keys).
- **File encryption key / keyring (`DOCUMENT_ENCRYPTION_KEY`)**: AES-256-GCM key(s) for
  `kit/storage`. **Losing a key still referenced by stored files makes those files — and their
  backups — permanently unreadable.** Rotation and `Reencrypt` steps:
  [OPERATIONS.md — Rotating keys](OPERATIONS.md#rotating-keys) and
  [SECURITY.md — Data at rest](SECURITY.md#data-at-rest).
- **Internal CA private key and service certificates (`TLS_CA_PATH`, `TLS_CERT_PATH`,
  `TLS_KEY_PATH`, `PUBLIC_TLS_*`)**: service identity and mTLS trust. Renewal, CA rotation and
  compromise response: [OPERATIONS.md — Rotating keys](OPERATIONS.md#rotating-keys) and
  [OPERATIONS.md — A stolen certificate or CA key](OPERATIONS.md#a-stolen-certificate-or-ca-key).
- **Other service secrets** (datastore credentials, `RESEND_API_KEY`, `SMS_WEBHOOK_TOKEN`, and
  port-specific keys such as `OTP_AES_KEY` in `ports/saas-auth` or link-signing secrets): see
  [configuration.md](configuration.md) and each port's report below.

## Data of the `ports/` services

The five `saas-core` ports under `ports/` are reference ports outside the v1 compatibility promise
([COMPATIBILITY.md](COMPATIBILITY.md#3-what-is-not-covered)). Each port runs with
`service.WithoutBus()` (no Redis Streams bus), uses Redis for rate limits and — except
`saas-gateway` — JWT revocation (`jwt:*`) and pub/sub, and needs `MONGO_DATABASE` set to keep using
the original service's database. All MongoDB collections below are verified directly in each port's
store code; see each port's document for full details, Redis channel/limiter names and migration
notes.

| Port | Doc | Verified MongoDB collections | Other local state |
|---|---|---|---|
| `ports/saas-chat` | [saas-chat.md](ports/saas-chat.md) | `messages`, `support_agents`, `complaint_tickets`, `admin_audit` | Encrypted ticket attachments on disk (`STORAGE_BASE_DIR`, default `./data/attachments`) via `kit/storage` (`ATTACHMENT_ENCRYPTION_KEY` / `DOCUMENT_ENCRYPTION_KEY`) |
| `ports/saas-notification` | [saas-notification.md](ports/saas-notification.md) | `notifications` (30-day TTL on `created_at`), `admin_notification_sends`, `admin_audit` | None (in-memory SSE hub; Redis pub/sub `notify:global`, `notify:tenant:<id>`, `account:events`) |
| `ports/saas-gateway` | [saas-gateway.md](ports/saas-gateway.md) | `platform_versions` (document `_id: "global"`), `admin_audit` | None (Redis rate limits only: `gateway`, `gateway-sse`) |
| `ports/saas-auth` | [saas-auth.md](ports/saas-auth.md) | `users`, `audit_log`, `reviewers`, `pending_signups`, `pending_email_changes`, `admin_audit` (`pending_*` swept every minute) | Encrypted KYB/KYE documents on disk (`STORAGE_BASE_DIR`, default `./data/documents`) via `internal/docstorage` (`DOCUMENT_ENCRYPTION_KEY`); MongoDB OTPs encrypted with `OTP_AES_KEY` |
| `ports/saas-user` | [saas-user.md](ports/saas-user.md) | `services`, `jobs`, `wallets`, `transaction_ledger`, `platform_config`, `subscriptions`, `ratings`, `payout_requests`, `employee_locations`, `admin_audit` | Encrypted service photos on disk (`STORAGE_BASE_DIR`, default `./data/service_photos`) via `internal/docstorage` (`DOCUMENT_ENCRYPTION_KEY`); Redis KV/limiter keys for idempotency and location throttling |
