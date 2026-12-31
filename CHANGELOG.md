# Changelog

All notable changes. Versions are tags `vX.Y.Z` (repository) and `kit/vX.Y.Z` (Go module).
`make release` refuses a version without a section here.

## v1.0.0

Everything since v0.1.0. Moving a project from v0.1.0: [UPGRADING.md](docs/UPGRADING.md).
v1 is the first release covered by the [compatibility policy](docs/COMPATIBILITY.md).

### Breaking

**Names and paths**
- The repository, Go modules, generator and images were renamed. Module paths
  `github.com/omarmaarouf18/core-framework/...` are now `github.com/omarmaarouf18/weft/...`; the
  generator `tools/corectl` (`corectl`) is `tools/weft` (`weft`); images `core-<service>` are
  `weft-<service>`; the compose markers `# corectl:services` / `# corectl adds new services here` are
  `# weft:services` / `# weft adds new services here` (`weft new service` needs the new marker).

**Redis and MongoDB moved out of the core (ADR 0005, WEFT-2)**
- The `kit` module no longer depends on go-redis, the MongoDB driver or miniredis. Infrastructure
  comes from driver modules `drivers/redis` and `drivers/mongo`, passed with
  `service.With(redis.New(redis.Required()), mongo.New(mongo.Required()))`.
- Removed from `kit/service`: `RequireMongo`, `RequireRedis`, `Service.Mongo`, `Service.MongoClient`,
  `Service.Redis`, `Config.MongoURI`, `Config.MongoDatabase`, `Config.RedisURI`. Use the driver's
  `Database()`, `Client()` and the capability fields `s.Bus`, `s.KV`, `s.PubSub`, `s.Limits`.
  `REDIS_URI`, `MONGO_URI` and `MONGO_DATABASE` are now read by the drivers, so a service that does not
  pass a driver ignores them.
- Removed packages and symbols: `kit/mongox` and `kit/redisx` (now `drivers/mongo`, `drivers/redis`),
  `bus.NewRedis`, `bus.Redis`, `bus.RedisOptions` (now `redis.NewBus`, `redis.BusOptions`),
  `ratelimit.NewRedisClient`, `ratelimit.NewRedisClientFromEnv`.
- `jwt.Options.Redis` is `jwt.Options.Store` (a `kv.Store`) plus `jwt.Options.Events` (a
  `pubsub.Publisher`); `jwt.ErrNoRedis` is `jwt.ErrNoStore`. `ws.Options.Redis` is `ws.Options.PubSub`.
  `ratelimit.NewRateLimiter`, `NewAuthRateLimiter` and `NewReviewerRateLimiter` take a `ratelimit.Store`
  instead of a `*redis.Client`; `ratelimit.ErrNoRedisClient` is `ratelimit.ErrNoStore`.
- Rate-limit keys in Redis changed to `ratelimit:count:<prefix>:<key>` and
  `ratelimit:lockout:<prefix>:<key>`: counters and lockouts reset on the first deploy.
- The Redis driver needs **Redis 6.2 or later** (`GETDEL`, `SET ... KEEPTTL`).
- `s.Bus` is wrapped to count `bus_*` metrics: a type assertion on it needs `bus.Unwrap(s.Bus)`.
- Outside dev a missing capability is nil and fails closed (`jwt` refuses to start without a
  `kv.Store`, rate limiters deny every request); in dev it falls back to an in-memory stand-in.

**Access tokens are Ed25519 (ADR 0006, ADR 0010, WEFT-3, WEFT-12)**
- `JWT_SECRET` and HS256 are gone. Only the issuer signs, with `JWT_SIGNING_KEYS`
  (`kid:base64(seed),...`; generate with `weft keys`); every other service verifies with
  `JWT_PUBLIC_KEYS` or `JWT_JWKS_URL` (auth serves `/internal/jwks`). Every key set accepts EdDSA only.
  The one-time-code hashes have their own key, `OTP_KEY` (required outside dev).
- `jwt.Options.Secret` is `jwt.Options.Keys` (`NewSigningKeys`, `NewPublicKeys`, `NewRemoteKeys`,
  `SigningKeysFromEnv`, `VerifierKeysFromEnv`); a service that only verifies calls `s.TokenVerifier()`.
- **Every access token issued before the switch stops verifying**, and auth refuses the refresh tokens of
  earlier versions (see "Refresh tokens and internal callers"), so every user signs in once more. Pending
  one-time codes become invalid.

**Service identity comes from mTLS certificates (ADR 0007, ADR 0010, WEFT-3, WEFT-12)**
- Removed: `auth.GatewayOnly`, `auth.InternalOnly`, `auth.HeaderGatewaySecret`,
  `auth.HeaderInternalToken`, `service.Config.GatewaySecret`, `service.Config.InternalToken`, and the
  `InternalToken` option of `grpcx.ClientOptions`, `grpcx.ServerOptions` and `svcclient.Options`.
- Removed settings stop the service at start-up, in dev too, naming the replacement: `JWT_SECRET`,
  `GATEWAY_SECRET`, `INTERNAL_SERVICE_TOKEN` (and their `_FILE` forms), and `JWT_ALGORITHM` set to
  anything but `EdDSA`.
- Internal routes use `s.ServicesOnly(names...)` (callers identified by certificate; the gateway is
  refused unless named). `BehindGateway` accepts public routes only from the certificate named
  `GATEWAY_IDENTITY` (default `gateway`) outside dev. Certificates must carry the service name. `grpcx`
  servers outside dev refuse peers without a verified certificate. Callers without a certificate are
  accepted only in dev, and `auth.ServiceOptions` refuses them by default.
- The gateway no longer adds `X-Gateway-Secret`. It still removes `X-Gateway-Secret` and
  `X-Internal-Token` from client requests. A backend that is not on weft and checks either header
  must move to certificates.

**A smaller public API before the v1 freeze**
- `kit/textguard` is removed: its word list is specific to one application's app-store rules
  (payment wording in student-visible text). Nothing in weft imported it, and it is not in any
  v1 module. It stays in the git history before `be68bf6` for an application that wants it.
- `kit/secrets` is now `kit/internal/secrets`. Use `config.Env.Secret` and
  `config.Env.OptionalSecret`, which apply the same rule; `secrets.MinSecretBytes` and `secrets.Check`
  are no longer importable.
- **Experimental** (doc comment starts with `Experimental:`, outside the v1 promise, see
  [COMPATIBILITY.md section 3](docs/COMPATIBILITY.md#3-what-is-not-covered)): `kit/storage` (the bytes
  it writes stay covered as a file format), `kit/redact` and `kit/passwordpolicy`. They stay
  importable because ports and drivers in other modules use them, but their API may change in any
  release until it is promoted in a minor release.
- `httpx.RateLimiter` and `httpx.NewRateLimiter` are removed: an undocumented wrapper of
  `ratelimit.RateLimiter` that nothing used. Use `ratelimit.RateLimiter` directly.
- `ratelimit.ReviewerRateLimiter` and `ratelimit.NewReviewerRateLimiter` are removed: a limiter
  specific to one application's reviewer console. `ratelimit.NewAuthRateLimiter` (failures lock for
  up to 5 minutes) is the general one.
- `kit/resilience` has a new, smaller API without `gobreaker` types and is **Experimental**: each `Client`
  or `RoundTripper` owns its circuit breaker and reports it with `Stats()`; there is no package-level
  registry. `svcclient` keeps retries, circuit breaking and response caps, and re-exports the error of
  the cap as `svcclient.ErrResponseTooLarge`.
- Every remaining exported symbol of the core, auth, HTTP and remaining packages has a recorded
  decision in [docs/api-audit](docs/api-audit/core.md).

**Production startup refuses a missing event bus; `-check-env` runs the real checks**
- Outside dev a service whose drivers provide no event bus now fails at start-up instead of falling
  back to the in-process bus with a warning, which lost events on restart and never reached other
  instances. Add a bus driver (`redis.New(...)`), or pass the new `service.WithoutBus()` if the service
  neither publishes nor subscribes (the gateway does); its `s.Bus` then returns `service.ErrNoBus`.
  Dev (`APP_ENV=local|test`) keeps the in-memory bus.
- `-check-env` used to read only the shared settings, so it printed "ok" for a service that then
  failed to start on a missing `REDIS_URI`, an unreadable certificate or a missing bus driver. It now
  runs the same checks as start-up (shared settings, TLS files, every driver's `Configure`, the bus
  driver) and still connects to nothing.
- New optional `service.Provider` (`Provides() []string`) lets a driver say what it will provide
  before it connects; the redis, mongo and otlp drivers implement it.

**Access token default and revocation cost**
- `jwt.DefaultAccessTTL`, the lifetime of a token when `Options.AccessTTL` is zero, is **15 minutes**
  (was 24 hours), matching the auth service's `ACCESS_TTL` default and the documented one. Code that
  builds a `jwt.Manager` without `AccessTTL` now issues 15-minute tokens; set `AccessTTL` (up to
  `MaxAccessTTL`, 24 hours) to keep longer ones. Refresh tokens are unchanged.
- Checking a token's revocation now takes **one store request**, not up to four: `CheckRevocation`
  reads the store generation, token, session and user markers together. New optional
  `kv.BatchGetter` (`GetMany`), the helper `kv.GetMany` and the opt-in suite `kvtest.RunGetMany`;
  the in-memory store and the Redis driver (one `MGET`) implement it, and a store without it is read
  marker by marker as before.

**Gateway client address**
- Behind a proxy listed in `TRUSTED_PROXIES`, the gateway (and `ports/saas-gateway` with
  `TRUSTED_PROXY_IPS`) now takes the client address from the right of `X-Forwarded-For`: the first
  address that is not listed, not the first entry. A deployment with more than one proxy in front (for
  example a CDN before the TLS terminator) must list all of them, or the nearest unlisted proxy is
  seen as the client ([gateway.md, G6](docs/gateway.md)).

**Refresh tokens and internal callers**
- auth signs the refresh records it stores (key derived from `OTP_KEY`) and refuses unsigned ones: refresh
  tokens from before this release stop working and users sign in once more. Rotating `OTP_KEY` now also ends
  refresh tokens. A refresh token is about 180 characters long (was 64); check clients that store it in a
  column of a fixed size.
- auth and notification admit on `/internal/users/` and `/internal/notifications` only the services named in
  the new `INTERNAL_CALLERS` (was: any service of the internal CA). Unset admits none.
- auth refuses to start with `OTP_TTL` above `15m` or `OTP_MAX_ATTEMPTS` outside 1 to 10.
- `/auth/refresh` answers 503 and does not consume the token when a store is unreachable (was 401), and
  `/internal/users/{id}/role` answers 503 when existing tokens cannot be revoked (was 204).

**TLS to Redis and MongoDB**
- Outside dev a service refuses a Redis or MongoDB connection without TLS. Use `rediss://` and `tls=true`, or
  set `REDIS_ALLOW_PLAINTEXT=true` / `MONGO_ALLOW_PLAINTEXT=true` for a network you trust.
- A `REDIS_URI` that cannot be read stops the service at start-up, and with Sentinel the user, the database
  and TLS of the URI apply, not only the password.
- Outside dev every route under `/internal/` needs a client certificate, also without `ServicesOnly`.

### Added
- **Certificates.** Renewed TLS certificates, keys and CA files are used without a restart; new
  `tlsx.Current`, `tlsx.Listening` and `tlsx.Transport` (#44).
- `JWT_ISSUER` (optional) binds access tokens to one environment through the `iss` claim.
- `HTTP_WRITE_TIMEOUT` (60 s) disconnects a client that accepts no data, and `HTTP_MAX_CONNECTIONS` (off)
  caps open connections. New `redact.Tokens` and `(*grpc.Driver).AllowServices`.
- `jwt.Options.SessionTTL`: how long session and user revocations are remembered, for issuers with refresh
  tokens that live longer than 8 days.
- `httpx.NewBufferPool` (reusable buffers for `httputil.ReverseProxy`, used by the gateways) and `mongo.All`
  in `drivers/mongo` (reads a cursor into a slice with far less memory than `cursor.All`).
- `ports/saas-chat`: console staff levels, moving a ticket to a colleague, custom console roles, two-week
  ticket figures and the deletion of an account's chat data
  ([port report](docs/ports/saas-chat.md)).
- Runnable `Example` tests for `service`, `bus`, `kv`, `auth/jwt`, `auth` and `httpx` (#15), and a paginated
  `GET /orders` in `examples/orders` (#55).
- [docs/STATE.md](docs/STATE.md): where data lives, what is safe to lose and what to back up (#52).
- Tests that pin the metric names, their labels and the security-event log fields to
  [docs/OPERATIONS.md](docs/OPERATIONS.md) (#22).
- **Capabilities and drivers (ADR 0005, ADR 0009).** `kv.Store`, `pubsub.PubSub`, `ratelimit.Store`
  next to `bus.Bus`, each with an in-memory implementation and an exported conformance suite
  (`bustest`, `kvtest`, `pubsubtest`, `ratelimittest`). `service.Driver`, `service.With`,
  `Service.Provide`, `Service.ProvidedBy`. New modules `drivers/redis` (bus on Streams, kv, pubsub,
  rate-limit script, Sentinel), `drivers/mongo` and `drivers/otlp` (OTLP/HTTP trace export, standard
  `OTEL_*` variables). Driver helpers in `bus`: `PublishSettings`, `SubscribeSettings`, `InjectTrace`,
  `ExtractTrace`, `ValidateName`. Optional interfaces are how capabilities grow without breaking
  drivers.
- **Tokens and identity.** Key ids and rotation, a JWKS endpoint (`/auth/.well-known/jwks.json` public,
  `/internal/jwks` for services), cached and fail-closed JWKS fetching; `tlsx.PeerName`,
  `auth.ServiceFrom`, `auth.FromGateway`, gRPC `AllowServices` / `DenyServices`;
  `testutil.NewTokens`; `weft keys` and `weft secret`.
- **Secrets from files.** Any variable can come from `NAME_FILE`; setting both is an error.
- **Storage.** `DOCUMENT_ENCRYPTION_KEY` accepts a keyring (`k2:<hex>,k1:<hex>`) with key ids in the
  file header and `LocalStorage.Reencrypt`. A single key still reads and writes the v0.1.0 format.
- **Observability.** `bus_published_total`, `bus_handled_total{outcome}`,
  `bus_handler_duration_seconds` on every service's bus.
- [docs/events.md](docs/events.md): every topic and pub/sub channel weft publishes or consumes (`users.created`,
  `notifications.send`, `account:events`), the additive-only rule and the dead-letter naming, with tests
  that decode a committed fixture of each payload and ignore unknown fields.
- Golden tests for every persisted and wire format: the access token and key set, the revocation keys, encrypted
  files (both versions), the Redis keys and stream fields, and the auth service's code and refresh-token records.
  Fixtures committed from v1.0 are read by tests, so a v1.x change that cannot read what v1.0 wrote fails a test
  ([COMPATIBILITY.md](docs/COMPATIBILITY.md), 2.6). No format changed.
- `services/auth/openapi.yaml`: the auth service's routes, status codes and error codes (the error-body
  inconsistencies are listed in it and frozen for v1). A test runs every operation and status against the real
  handlers and fails when the spec and the code differ. No behaviour changed.
- [docs/notification-api.md](docs/notification-api.md) and `services/notification/openapi.yaml`: the
  notification service's routes, errors and WebSocket frames, and [docs/gateway.md](docs/gateway.md): the 13
  numbered guarantees of the gateway. Tests run every documented route, status code, frame and guarantee against
  the real handlers and fail when the page and the code differ. No behaviour changed.
- `kv.SetNXer` (`SetNX`), an optional interface of `kv.Store` (ADR 0009): store a key only if it is
  absent, atomically (idempotency keys, in-flight locks). `kv.Memory` and the Redis driver's `KV`
  (`SET NX PX`) implement it; the helper `kv.SetNX` returns `kv.ErrNoSetNX` for a store without it,
  and the opt-in suite is `kvtest.RunSetNX` (#149).
- `bus.Drainer` (`Drain`), an optional interface of `bus.Bus` (ADR 0009): `Close` with a bound. `bus.Memory`
  and the Redis driver implement it; the helper `bus.Drain` falls back to `Close`, and the opt-in suite is
  `bustest.RunDrain`.
- `httpx.Page`, `PageFrom`, `PageResult`, `WritePage`: pagination helpers (WEFT-5).
- `ws.Options.Subprotocols`, `ws.NewHubContext` (returns the subscription error) (WEFT-1).
- `ports/saas-chat`: saas-core's chat service on weft, with a port report in
  `docs/ports/saas-chat.md` (WEFT-1, WEFT-12, WEFT-77).
- Documentation: compatibility policy ([COMPATIBILITY.md](docs/COMPATIBILITY.md), ADR 0008), the
  direct-dependency review ([DEPENDENCIES.md](docs/DEPENDENCIES.md)), the post-1.0 scope in
  [ARCHITECTURE.md](docs/ARCHITECTURE.md), ADRs 0005 to 0010, the framework docs rewritten stack-neutral,
  the upgrade guide ([UPGRADING.md](docs/UPGRADING.md)). MIT [LICENSE](LICENSE).

- `jwt.ErrStoreReset` and the Redis key `jwt:store_generation` (see Fixed).
- `httpx.DecodeJSON` / `httpx.DecodeJSONLimit` decode one JSON value from a request body with a size
  cap (1 MiB by default), reject trailing data, and answer 400 `invalid_json` or 413 `body_too_large`
  (new `httpx.ErrCodeBodyTooLarge`) through `WriteSafeError`.
- `config`: `Env.Blob` and `Env.OptionalBlob` read a secret that is not a shared password (a
  service-account JSON, an FCM or APNs key) without the strength rule, and `Env.Redact` strips every
  value read through `Secret`, `OptionalSecret`, `Blob` or `OptionalBlob` from text before it is
  logged (#135).
- `ports/saas-gateway`, `ports/saas-auth`, `ports/saas-user` and `ports/saas-notification`: saas-core's
  other services on weft, each with an image `ghcr.io/omarmaarouf18/weft-saas-<service>` and a port report
  in [docs/ports](docs/ports). With the optional `LEGACY_INTERNAL_TOKEN`, `ports/saas-notification`
  can call the original auth-service while that one is not ported yet. `bench/saas-core` runs the same traffic against the original services
  and the ports and compares them (#39). `ports/saas-auth`
  and `ports/saas-user` must run as the original images' user (`user: "100:101"` in compose) to write
  to existing storage volumes. `-check-env` of every port reports the service's own variables too.
  `ports/saas-chat` refuses users auth-service marks inactive, and outside dev the published development
  encryption key. In `ports/saas-user` a location update cannot pass the 3 s minimum while the previous
  one is being recorded. When the limiter store is down the ports still deny, with 503 and `Retry-After`
  instead of the 429 of the originals.
- `service.WithInternalIdentity` (one listener with an external and a mesh certificate, built on
  `tlsx.TwoIdentities`), `service.WithBodyLimit` and `httpx.MaxBytesBy` (body limit by path), and
  `service.WithConfigCheck` (a service's own settings are checked at start-up and by `-check-env`)
  (#140, #141, #142).
- `ratelimit.RateLimiter.Decide` answers `Allow`, `Limited` or `Unavailable`, and `httpx.RateLimit` /
  `httpx.WriteDecision` turn that into 429 `rate_limited` or 503, both with `Retry-After` (#133). A nil
  limiter passed to `httpx.RateLimit` fails closed with 503; leave the middleware out to run without
  a limit.
- `ratelimit.Policy.FixedWindow` ends a count `Window` after its first event; `NewRateLimiter` sets it.
  Before, every request kept the count alive, so a steady client far below the limit was locked in the
  end (at 300 per minute, 6 requests per minute locked at request 301). `Lockout`, `AuthRateLimiter`
  and policies that leave it unset still count failures until `Window` passes without one. A
  `ratelimit.Store` outside this repository must honour the field; `ratelimittest` checks it.
- `ratelimit.NewLockout(store, prefix, Policy)` with `Locked`, `RecordFailure` and `Reset` locks a key
  after failures under any `Policy`, per client or as one global ceiling over all clients. It fails
  closed like the other limiters. `Window` restarts on each failure, and a global ceiling lets anyone
  lock everybody out (#145).
- `pubsub.SubscribeSkipOwn` and the optional `pubsub.OwnSkipper` interface leave out this instance's own
  messages without changing the payload; `pubsub.Memory` and the Redis driver implement it.
  `Memory.NewInstance` stands for another instance on the same in-process broker, and
  `pubsubtest.RunSkipOwn` is the opt-in suite (#131).
- `testutil`: the fakes every port rewrote. `FaultKV` is an in-memory `kv.Store` that fails per operation
  and key, `Limits` is a `ratelimit.Store` with `Flush` and `Calls`, `Tokens.Claims` and
  `Tokens.IssueClaims` sign any claims, and `PeerState(name)` plays a verified peer certificate. A test
  keeps `testutil` out of production code (#150).

### Changed
- gRPC is a driver. `drivers/grpc` (its own module) holds the server and client (`kit/grpcx` moved to
  `drivers/grpc/grpcx`, same API), and `Service.GRPC`, `Service.Dial` and `Service.GRPCAddr` became
  `Driver.Server`, `Driver.Dial` and `Driver.Addr`. The `kit` module no longer requires gRPC, protobuf
  or OpenTelemetry, and the `nogrpc` build tag is gone: a service links gRPC (about 11.6 MiB) only when it
  passes `grpc.New()` to `service.With`. Drivers with a listener of their own implement the new
  `service.Listener` interface. Approved by the owner on 2026-12-19 (decision card in the project).
- Tracing is opt-in. `kit/obs` and `kit/bus` no longer import OpenTelemetry: `obs.Middleware`,
  `obs.Transport`, `bus.InjectTrace` and `bus.ExtractTrace` go through a dependency-free hook
  (`obs.UseTracing`) that `drivers/otlp` fills when a service uses it. `obs.Setup` is deprecated and does
  nothing (it only installed propagators; `otlp.New()` does that now). A service without the otlp driver is about
  1.9 MiB smaller and does 34 fewer allocations per request, but creates no spans and does not
  forward `traceparent`. gRPC builds keep their OpenTelemetry interceptors.
- Dependencies are kept on their latest releases; go-redis is back on v9.24.1 (no pin).
- The gateway's `TRUSTED_PROXIES` accepts CIDR ranges (`10.0.0.0/8`) next to single addresses, and an entry
  that is neither stops the gateway at start-up instead of silently trusting nobody (#144).
- `drivers/redis` sizes connection buffers for the kit's small commands: 4 KiB read and write per
  pooled connection and 16 KiB per pipeline connection, instead of go-redis's 32 KiB and 128 KiB. With
  40 connections busy this holds about 1 MiB of heap instead of 3.2 MiB. A Redis URI that sets the
  sizes keeps them.
- `passwordpolicy` builds its common-password set on first use, not at program start, and `storage`
  validates keys without a regular expression; neither costs heap in a service that never calls it.
- `httpx.Auditor` makes its shipping queue when it first ships to a Sink, not in `NewAuditor`.
  Every service has an Auditor and few set a Sink, so each one held about 110 KB of heap (1000
  empty events) for nothing; idle heap of the saas-core ports drops from about 0.78 MiB to 0.67 MiB.
- `service.Config` gains `GatewayIdentity`; `service.Service` gains `KV`, `PubSub`, `Limits`,
  `HTTPClient`, `TokenVerifier`, `ServicesOnly`.
- The ready services and `examples/orders` use the drivers, Ed25519 tokens and certificates. The
  `deploy/` stack and `.env.example` use `JWT_SIGNING_KEYS`, `OTP_KEY` and `JWT_JWKS_URL`.
- The generator templates use `service.With(...)` and `s.TokenVerifier()`. Services you generated
  earlier are yours and are not changed: see [UPGRADING.md](docs/UPGRADING.md).
- `gorilla/websocket` stays on an untagged commit on purpose: no tag contains the fix for
  GO-2026-6278 (see DEPENDENCIES.md).
- Token verification reads the revocation store once more per token. Outside dev, `jwt.Manager.Issue`
  needs a reachable store, and the first check or sign-in on a new store waits up to one second once.

### Fixed
- auth: a revoked session is remembered for longer than `REFRESH_TTL` (was 8 days), and deleting or losing the
  store's generation marker ends refresh tokens too, not only access tokens.
- auth: `users.created` is published even when the bus was unreachable at sign-up or the service stopped right
  after it. It can arrive late or twice; the message key is the user id.
- auth: `/auth/otp/verify` is also limited per client address, and a refresh no longer leaves a mark of each used
  token in Redis for 30 days.
- Rate limits count IPv6 clients by /64. Signed tokens, `Bearer` credentials and query strings stay out of logs
  and traces.
- `jwt`: a slow or unreachable issuer no longer delays requests whose key is cached, and a service that starts
  before its issuer verifies tokens within a second of the issuer answering. Errors about `JWT_SIGNING_KEYS` and
  `JWT_PUBLIC_KEYS` name the malformed item by position, never its value.
- `drivers/redis`: bus subscriptions no longer use connections of the pool. A service with more subscriptions
  than pool connections had every other Redis call wait up to 2 s.
- `drivers/otlp`: a service call made from a bus handler gets a client span, and a failed export is logged at most
  once a minute through the service's logger (#33).
- `ws`: a connection that joined a room while it was being closed stayed in the room forever, and one that arrived
  after `Hub.Close` was never disconnected (#37). Connecting and disconnecting a user costs the same with any
  number of open connections.
- `resilience`: a request that its own caller cancelled no longer counts against the circuit breaker.
- `ports/saas-user`: negative and non-finite amounts are refused everywhere, and customers see approximate courier
  positions without identities. `ports/saas-auth`: changing the email address needs the current `password`, and
  wrong one-time codes are counted on their own and per address. `ports/saas-gateway`: the version gate never waits
  for MongoDB. `ports/saas-chat`: made-up reviewer tokens no longer lock real reviewers out.
- Dependencies updated for reachable vulnerabilities in grpc, OpenTelemetry and `gorilla/websocket`.
- Revoked tokens became valid again after the revocation store lost its data (for example a Redis
  flush). The store now carries a generation marker (`jwt:store_generation`); a store that lost its
  data fails closed (`jwt.ErrStoreReset`) instead of accepting tokens that were revoked.
- A bus message whose handler ran longer than `ClaimIdle` (30 s by default, half of `HandlerTimeout`), or
  that waited that long for a free handler, was delivered a second time while the first was still at
  work. The Redis driver now renews its claim on such messages.
- `Bus.Close` and a service's shutdown cancelled running bus handlers at once. They now stop new
  deliveries and let the handlers finish: `Close` waits up to `HandlerTimeout`, a service up to what is
  left of `SHUTDOWN_TIMEOUT` and then cancels them. **Handlers' contexts no longer end when the
  subscription's context does**, so a handler that only returns when its context ends now holds
  shutdown up to that bound.
- Every start of a service left one more consumer in each Redis consumer group. An instance now removes its
  consumer when it stops, and running ones remove those of crashed instances after an hour. A
  consumer that still has pending messages is kept until another instance has claimed them. A Redis
  user limited by ACL needs `XINFO CONSUMERS` and `XGROUP DELCONSUMER`; without them the bus works and logs
  a warning.
- The container health check (`/app -healthcheck`) of a gateway with a plain public listener and `TLS_*`
  files set now probes over HTTP instead of failing. Only `PUBLIC_TLS_CERT_PATH` selects TLS on a public
  listener; `TLS_*` files (outbound only) never do.
- `svcclient`: a negative `MaxRetries` now means no retries (one attempt); before, GET and HEAD returned a
  nil response with a nil error. The retry loop always makes at least one attempt (#148).
- `services/notification`: a `notifications.send` message that was delivered again (for example because the
  first write timed out after it was stored) created a second notification. The id now derives from
  the message, so it stays one.

### Build, release and tooling

- CI also runs the MongoDB tests on MongoDB 6.0, 7.0, 8.0 and 9.0 (`make mongo-test`, #32), a real OpenTelemetry
  collector (`make otlp-test`, #33) and the fuzz targets (`make fuzz`, #37).
- Published images carry an SBOM, their runtime base is pinned by digest, and a publish started by a person waits
  for the `release` environment.
- `make release` and Release Stable cut release candidates (`vX.Y.Z-rc.N`): the tags and the GitHub prerelease are made
  on `dev` as for a stable release, but `main` does not move. `make release-dry-run` checks it. The go/no-go checklist
  for v1.0.0 and the 14-day bake are in [docs/WORKFLOW.md](docs/WORKFLOW.md).
- Modules are tagged in lockstep: `vX.Y.Z`, `kit/vX.Y.Z`, `drivers/<name>/vX.Y.Z`. A driver requires the
  lowest kit it works with, so a driver patch never forces a kit upgrade. `make release` refuses a
  version without a section in this file; `make release-dry-run` rehearses a release.
- Release channels: `main` carries stable releases, `dev` publishes betas (`vX.Y.Z-beta.N`, `:beta`
  images); both are protected by rulesets. Images are `ghcr.io/omarmaarouf18/weft-<service>` with
  `X.Y.Z`, `X.Y`, `latest`.
- A weekly Go toolchain upgrade workflow that opens a PR only if the gate, the fail-closed tests and a
  benchmark comparison pass (scheduled runs stay dry runs until those tests exist).
- `go-upgrade.yml` also fixes reachable vulnerabilities on its own every day: it moves Go to the release that fixes a standard-library advisory (no 14-day wait) and each vulnerable dependency to its fixed version, runs the gate and opens a PR to `dev`, which auto-merges when `AUTO_MERGE_UPGRADES` is `true`. The routine Go bump stays weekly.
- The `Stack smoke test` also covers JWKS verification (a random signature, edited claims or no
  signature are refused), refresh-token rotation and reuse detection, WebSocket close on logout, and
  mutual TLS between services (a second run against `deploy/docker-compose.mtls.yml`, certificates from
  `scripts/smoke-certs.sh`, `make up-mtls`). The `main` ruleset requires `Gate`, `Stack smoke test` and
  `API compatibility`, as `dev` does.
- `make outage-test` and tests that kill Redis, MongoDB and the token issuer under running components
  and check that they deny and recover.
- An API compatibility check on every pull request (`scripts/api-check.sh`, the `API compatibility` job, `make api-check`): `apidiff` compares the exported Go API of `kit` and each driver with the pull request's base and fails on a breaking change. An intended break is listed, with a reason, in `.github/api-breaks.allow` ([COMPATIBILITY.md](docs/COMPATIBILITY.md), section 7).

## v0.1.0

First release, extracted from saas-core and elmetr-academy.

### kit
- `service`: one-call bootstrap (`service.Main`) with logging, request ids, panic recovery, security
  headers, body limits, read timeouts, `/healthz` `/readyz` `/metrics`, graceful drain, `-check-env`
  and `-healthcheck`; options `RequireMongo`, `RequireRedis`, `BehindGateway`, `PublicListener`.
- `auth/jwt`: instance-based HS256 manager merging both projects: tenant id, sessions, client, AMR,
  revocation by token, session or user, fail-closed lookups with one blip retry.
- `auth`: `GatewayOnly`, `InternalOnly`, `RequireUser` (roles, optional query token).
- `bus`: Redis Streams consumer groups with retries, dead letters, crash recovery and trace
  propagation; in-memory twin for dev.
- `svcclient`, `grpcx`, `ws`, `obs`, `config`, `logx`, `mongox`, `redisx`, `tlsx` policy: new.
- `httpx`, `ratelimit`, `resilience`, `storage`, `redact`, `passwordpolicy`, `textguard`, `secrets`,
  `testutil`: carried over; the security-event auditor no longer depends on AWS.

### services
- `gateway`, `auth`, `notification`: see README.

### tooling
- `weft new service`, the gate, hooks, CI, images, releases.
