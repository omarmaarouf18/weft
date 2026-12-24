# Upgrading from v0.1.0 to v1

This guide moves a project that was built on weft v0.1.0 (then called `core-framework`; the first
commit, `9485bd2`, never got a tag) to v1. [CHANGELOG.md](../CHANGELOG.md) lists every change;
this page says what to do about the ones that break you, in the order that works.

Moves **inside** v1 (`v1.2` to `v1.3`) are `go get` plus a rebuild, as the
[compatibility policy](COMPATIBILITY.md) promises. This guide is only for the jump from v0.1.0.

## What changes, in short

| Area | v0.1.0 | v1 | Needs a cutover? |
|---|---|---|---|
| Names | `core-framework`, `corectl`, `core-<service>` images | `weft`, `weft`, `weft-<service>` | No |
| Redis and MongoDB | built into `kit` | driver modules you pass to `service.With` | No |
| gRPC and tracing | built into `kit` | `drivers/grpc` and `drivers/otlp`, passed to `service.With` | No |
| Access tokens | HS256 with a shared `JWT_SECRET` | Ed25519; auth signs, others verify public keys | **Yes** |
| Service identity | `INTERNAL_SERVICE_TOKEN`, `GATEWAY_SECRET` | mutual-TLS certificate names | **Yes** |
| Redis | any version | 6.2 or later | Before the deploy |

The token and identity changes have no mixed mode: a v1 verifier refuses an HS256 token and a v1 service
refuses a caller without a certificate. Plan one cutover for every service (step 7).

## 0. Before you start

1. Redis must be **6.2 or later** (`GETDEL`, `SET ... KEEPTTL`). Check with `redis-cli INFO server`.
2. Every service needs a certificate from your internal CA whose **first DNS SAN (or CN) is the
   service's name** (`orders`, `auth`, ...), and the gateway's must match `GATEWAY_IDENTITY` (default
   `gateway`). v1 reads the caller's name from it ([ADR 0007](adr/0007-service-identity-from-certificates.md)).
   Mutual TLS was already required outside dev, so you likely have certificates; check the names.
3. Know what verifies your tokens. Anything that is not a weft service (another backend, a script)
   and checks HS256 tokens must verify Ed25519 tokens through the issuer's JWKS before the cutover: v1
   cannot issue HS256 tokens at all ([ADR 0010](adr/0010-remove-legacy-auth-modes.md)).

Each step below says how to check it worked and what breaks if you skip it.

## 1. Names and paths

```sh
grep -rl 'omarmaarouf18/core-framework' . --include='*.go' --include='go.mod' --include='go.work' \
  | xargs sed -i 's#omarmaarouf18/core-framework#omarmaarouf18/weft#g'
```

- Module paths: `github.com/omarmaarouf18/core-framework/...` becomes `github.com/omarmaarouf18/weft/...`.
- Generator: `go run ./tools/corectl ...` becomes `go run ./tools/weft ...`.
- Images: `ghcr.io/<owner>/core-<service>` becomes `ghcr.io/<owner>/weft-<service>`.
- In `deploy/docker-compose.yml`, rename the marker `# corectl:services` to `# weft:services`; `weft new
  service` refuses to run without it.

**Check:** `grep -rn 'core-framework\|corectl' .` finds nothing. **If skipped:** imports do not resolve;
`weft new service` fails on the marker; compose pulls images that are no longer published.

## 2. Modules

The `kit` module no longer contains Redis or MongoDB code. Add the driver modules next to it:

```sh
go get github.com/omarmaarouf18/weft/kit@v1.0.0
go get github.com/omarmaarouf18/weft/drivers/redis@v1.0.0
go get github.com/omarmaarouf18/weft/drivers/mongo@v1.0.0   # only if the service uses MongoDB
go get github.com/omarmaarouf18/weft/drivers/otlp@v1.0.0    # optional, trace export
go mod tidy
```

If you work in a checkout with `go.work`, add the `drivers/*` directories to it.

**Check:** `go list -m all | grep omarmaarouf18/weft` shows `kit` and the drivers at the same version, and
`kit`'s own `go.mod` has no go-redis or MongoDB requirement (only the drivers do). **If skipped:** the
driver packages in step 3 do not resolve.

## 3. Redis and MongoDB: `service.Main`

Drivers are options. The environment variables keep their names (`REDIS_URI`, `MONGO_URI`,
`MONGO_DATABASE`, the Sentinel variables), but they are read **by the driver**: a service that does not
pass the driver ignores them.

```go
// v0.1.0
service.Main("orders", setup, service.RequireMongo(), service.RequireRedis(), service.BehindGateway())

func setup(s *service.Service) error {
    orders := s.Mongo.Collection("orders")
    ...
}
```

```go
// v1
func main() {
    db := mongo.New(mongo.Required())
    service.Main("orders", func(s *service.Service) error { return setup(s, db.Database()) },
        service.BehindGateway(), service.With(redis.New(redis.Required()), db))
}

func setup(s *service.Service, db *gomongo.Database) error {
    orders := db.Collection("orders") // db is nil when MONGO_URI is unset in dev
    ...
}
```

**Redis and MongoDB need TLS outside dev (breaking).** A production service whose `REDIS_URI` is not
`rediss://`, or whose `MONGO_URI` has neither `tls=true` nor `mongodb+srv://`, does not start any more. Either
turn TLS on in the datastore and in the URI, or, for a network you trust, set `REDIS_ALLOW_PLAINTEXT=true`
and `MONGO_ALLOW_PLAINTEXT=true` before you deploy. `-check-env` (step 7) reports it without connecting. With
Sentinel, `REDIS_URI` now also gives the user, the database and TLS, not only the password: remove a database
number or user from it that you do not mean.

`Required()` keeps the old meaning of `RequireMongo`/`RequireRedis`: the URI is mandatory outside dev.
Imports are `github.com/omarmaarouf18/weft/drivers/redis` and `.../drivers/mongo`.

| v0.1.0 | v1 |
|---|---|
| `service.RequireMongo()`, `service.RequireRedis()` | `service.With(mongo.New(mongo.Required()), redis.New(redis.Required()))` |
| `s.Mongo` (the database) | `db.Database()` of the `mongo.New(...)` you passed |
| `s.MongoClient` | `db.Client()` |
| `s.Redis` (a `*redis.Client`) | the capability you need: `s.Bus`, `s.KV`, `s.PubSub`, `s.Limits`; or `rd.Client()` of the `redis.New(...)` you kept |
| `s.Config.MongoURI`, `MongoDatabase`, `RedisURI` | removed; the drivers read the variables |
| `kit/mongox`, `kit/redisx` | `drivers/mongo` (`mongo.Connect`), `drivers/redis` (`redis.Connect`) |
| `bus.NewRedis(rdb, bus.RedisOptions{})` | `redis.NewBus(rdb, redis.BusOptions{})` |
| `ratelimit.NewRedisClient(...)`, `...FromEnv` | `redis.Connect(ctx, redis.ConnectOptions{...})` |

Things that behave differently:

- A gateway that only needs shared rate limits uses `redis.New(redis.Required(), redis.Provide(redis.CapLimits))`.
- A production service needs a driver that provides the event bus (`redis.New(...)` does), or
  `service.WithoutBus()` if it neither publishes nor subscribes (the gateway). Without either it
  refuses to start instead of falling back to the in-process bus, which loses events on restart.
- In dev (`APP_ENV=local|test`) a capability no driver provides gets an in-memory stand-in, so a
  service runs with no infrastructure. Outside dev it is nil and fails closed: `jwt.New` refuses to
  start without a `kv.Store`, and rate limiters deny every request.
- `s.Bus` is wrapped to count `bus_*` metrics. A type assertion for an optional interface needs
  `bus.Unwrap(s.Bus)` ([how capabilities grow](drivers.md#how-capabilities-grow)).

**Check:** `go build ./...` passes (every removed name is a compile error), then start the service
against your Redis and MongoDB and check that `/readyz` answers 200. **If skipped:** the
service does not compile; a service that kept `service.Main(..., setup, ...)` without `service.With`
starts with no Redis, ignores `REDIS_URI`, and outside dev fails closed (see the table at the end).

## 4. Library calls

| v0.1.0 | v1 |
|---|---|
| `jwt.Options{Secret: ..., Redis: rdb}` | `jwt.Options{Keys: keys, Store: s.KV, Events: s.PubSub}` (step 5) |
| `jwt.ErrNoRedis` | `jwt.ErrNoStore` |
| `ws.Options{Redis: rdb}` | `ws.Options{PubSub: s.PubSub}`; `ws.NewHubContext` returns the subscription error |
| `ratelimit.NewRateLimiter(rdb, ...)`, `NewAuthRateLimiter` (`NewReviewerRateLimiter` is removed: it was specific to one application) | the same, with `s.Limits` as the first argument |
| `ratelimit.ErrNoRedisClient` | `ratelimit.ErrNoStore` |
| `s.GRPC()`, `s.Dial(target)`, `s.GRPCAddr()` | `g := grpc.New()` from `drivers/grpc`, passed to `service.With(g)`; then `g.Server()`, `g.Dial(target)`, `g.Addr()` |
| `kit/grpcx` | `drivers/grpc/grpcx` (same API) |
| `-tags nogrpc` | not needed: a service links gRPC only when it uses `drivers/grpc` |
| `obs.Setup()` | not needed (a no-op); add `drivers/otlp` to trace |

The Redis **key layouts of everything else are unchanged** (`jwt:denylist:`, `jwt:sid:`,
`jwt:invalidated_before:`, `auth:refresh:`, `bus:<topic>`, `ws:` channels), so existing access
tokens, revocations and streams keep working. There are two exceptions. Refresh records are now signed, so
auth refuses the ones an earlier version stored and each user signs in once more. Rate limiting keys are now
`ratelimit:count:<prefix>:<key>` and `ratelimit:lockout:<prefix>:<key>`, so counters and lockouts start
from zero on the first deploy.

**Check:** `go vet ./...`; a test that issues a token, revokes it and verifies it is refused (the
`kit/auth/jwt` tests do this on the in-memory `kv.Store`). **If skipped:** it does not compile.

## 5. Tokens: HS256 to Ed25519

Only the issuer (the `auth` service) holds a secret now. Everything else holds public keys.

1. Generate a key pair once:

   ```sh
   go run ./tools/weft keys k1       # prints JWT_SIGNING_KEYS (secret) and JWT_PUBLIC_KEYS (public)
   go run ./tools/weft secret        # a random 32-byte value for OTP_KEY
   ```

2. **auth**: set `JWT_SIGNING_KEYS` (a secret; mount it with `JWT_SIGNING_KEYS_FILE`) and `OTP_KEY`.
   Both are required outside dev. `OTP_KEY` keys the one-time-code hashes; it replaces the key that was
   derived from `JWT_SECRET`. If your services call `/internal/users/` on auth or `/internal/notifications` on
   notification, name them there in `INTERNAL_CALLERS` (certificate names, comma separated): any other
   service gets 403. `OTP_TTL` is now at most `15m` and `OTP_MAX_ATTEMPTS` between 1 and 10: auth refuses
   to start with more.
3. **every service that verifies tokens** (gateway excluded: it does not verify): set
   `JWT_JWKS_URL=https://auth:8080/internal/jwks` (fetched over mutual TLS, cached, refreshed) or
   `JWT_PUBLIC_KEYS`. Exactly one of the two; the URL must be https outside dev.
4. **Remove** `JWT_SECRET` and `JWT_ALGORITHM` everywhere. A v1 service refuses to start while either
   is set (unless `JWT_ALGORITHM=EdDSA`), and the message names the replacement.

In code, the issuer builds its keys from the environment and a verifier asks the service:

```go
// issuer (auth)
keys, signing := jwt.SigningKeysFromEnv(env, jwt.EnvOptions{Logger: s.Log})
jwtm, err := jwt.New(jwt.Options{Keys: keys, Store: s.KV, Events: s.PubSub, AccessTTL: ttl, Dev: s.Config.Dev, Logger: s.Log})
s.Handle("GET /auth/.well-known/jwks.json", signing.JWKSHandler())
s.Handle("GET /internal/jwks", s.ServicesOnly()(signing.JWKSHandler()))

// every other service
jwtm, err := s.TokenVerifier()
```

Tokens keep the same claims. They now carry a key id (`kid`) and `alg: EdDSA`. Rotating keys is in
[OPERATIONS.md](OPERATIONS.md#rotating-keys).

**Check:** `-check-env` passes on every service (step 7); `GET /auth/.well-known/jwks.json` through the
gateway returns your `kid`; a token from `/auth/otp/verify` is accepted by a verifier and one signed
with another key is refused. **If skipped:** every verifier refuses every token (401 on all
authenticated routes), or the service stops at start-up on `JWT_SECRET`.

**What users see at the cutover.**

- Every access token issued before the switch stops verifying (401).
- Refresh tokens keep working: they live in the key-value store under the same keys, so a client that
  refreshes on 401 gets a new token without signing in again. A client that does not must sign in.
- One-time codes sent but not yet entered stop working (their hash key changed); the user asks for a new
  one. They live five minutes by default.

## 6. Service identity: shared secrets to certificates

| v0.1.0 | v1 |
|---|---|
| `INTERNAL_SERVICE_TOKEN` and `auth.InternalOnly(token)` | `s.ServicesOnly("orders", "billing")` with the narrowest list; none named means any service of the CA, never the gateway |
| `GATEWAY_SECRET` and `auth.GatewayOnly(secret, skip...)` | `service.BehindGateway()`; the gateway's certificate name is `GATEWAY_IDENTITY` |
| `InternalToken` in `grpcx.ClientOptions`, `grpcx.ServerOptions`, `svcclient.Options` | removed; `grpcx.ServerOptions` has `AllowServices` and `DenyServices` |
| `auth.HeaderInternalToken`, `auth.HeaderGatewaySecret` | removed |

- Remove `INTERNAL_SERVICE_TOKEN` and `GATEWAY_SECRET` from every environment. They stop the service at
  start-up in v1, in dev too.
- In a handler, `auth.ServiceFrom(ctx)` is the verified caller's name (empty in dev, where there is no TLS).
- The gateway no longer sends `X-Gateway-Secret`. **A backend that is not on weft and checks that
  header (or `X-Internal-Token`) will start refusing traffic**; give it a check on the gateway's
  certificate instead. The gateway still strips both headers from client requests.
- `TRUSTED_PROXIES` must list **every** proxy in front of the gateway, not only the last one: the
  client is the rightmost `X-Forwarded-For` address that is not listed ([gateway.md, G6](gateway.md)).
- Outside dev a caller without a verified certificate gets 401, a caller with the wrong name gets 403.
  In dev calls without a certificate are let through.

**Check:** from a service with a certificate, call a `ServicesOnly` route (200); from the gateway (403
unless named) and with no certificate (401). `TestServiceIdentityFromCertificates` in `kit/service`
does this with real mutual TLS. **If skipped:** the service stops at start-up on the removed
variables; middleware you wrote on the shared headers no longer authenticates anything weft sends.

## 7. Roll out

Do the preparation first (it changes nothing for users), then cut over everything together.

1. Redis 6.2 or later, certificates with the right names, `JWT_SIGNING_KEYS` and `OTP_KEY` in your
   secret store (step 0 and 5).
2. Build and test on v1 (`go build ./... && go test ./...`), check every service's configuration without
   starting it:

   ```sh
   docker run --rm --env-file prod.env ghcr.io/<owner>/weft-auth:1.0.0 -check-env
   ```

   `-check-env` runs the same checks as start-up without connecting to anything (shared settings, removed
   variables, the TLS files, every driver's settings, the event bus driver) and reports every problem
   at once. It does not prove Redis or MongoDB are reachable; `/readyz` does.
3. Deploy auth and every verifier in the same rollout. During the overlap a v1 verifier and a v0.1.0
   issuer disagree and every authenticated request fails, so keep it short. A verifier that cannot
   reach auth's keys yet answers 503 on token routes and recovers by itself.
4. Check: `/readyz` of every service is green; `curl https://<public host>/auth/.well-known/jwks.json`
   returns your key; sign in, call an authenticated route, refresh, sign out and check the token is
   refused.
5. Expect one line in the log of the first service to check a token: "revocation store has no
   generation marker". v1 records the age of the revocation store in Redis (`jwt:store_generation`,
   [ADR 0011](adr/0011-revocation-store-generation-marker.md)) and treats a store without it as new.
   Everyone signs in again at this cutover anyway, so nothing more is lost; the marker then guards
   against the store being flushed later ([SECURITY.md](SECURITY.md#revocation-store)).

**Rolling back** to v0.1.0 is possible while you keep the old `JWT_SECRET`, `GATEWAY_SECRET` and
`INTERNAL_SERVICE_TOKEN` values: tokens issued by v1 stop verifying (users refresh), refresh tokens and
revocations stay valid, and the rate-limit keys of the two versions are separate. Do not turn on a
`DOCUMENT_ENCRYPTION_KEY` keyring (below) before you are sure: files written in its format cannot be read
by v0.1.0.

## 8. Your services and their tests

`weft new service` copies a template; the copy is yours and v1 does not touch it. Apply steps 1 to 6 to
it, or generate a new service and compare. Search for what to change:

```sh
grep -rnE 'core-framework|corectl|RequireMongo|RequireRedis|s\.Mongo|s\.Redis|s\.MongoClient|InternalOnly|GatewayOnly|JWT_SECRET|GATEWAY_SECRET|INTERNAL_SERVICE_TOKEN|ErrNoRedis|mongox|redisx' .
```

The compiler finds the rest. Tests written for v0.1.0 need these changes:

- Give the service a verifier key instead of a secret: `tk := testutil.NewTokens(t)`, set
  `JWT_PUBLIC_KEYS` to `tk.PublicKeys` in the test environment and issue tokens with `tk.Token(t, "alice")`.
- Drop `GATEWAY_SECRET`, `INTERNAL_SERVICE_TOKEN` and the `X-Gateway-Secret` / `X-Internal-Token` headers.
- `setup` now takes the database as an argument, so `setup(s, nil)` runs on the in-memory store.
- In dev (`APP_ENV=test`) there is no TLS, so `BehindGateway` and `ServicesOnly` let a call without a
  certificate through: a test that expected 401 for a request that bypasses the gateway now gets 200.
  The refusal outside dev is covered by the kit's own mutual-TLS tests; test your own allow lists with
  real certificates if the rule matters.
- Redis doubles are not needed: the in-memory stand-ins serve `s.KV`, `s.PubSub` and `s.Limits`.

## 9. Optional, once you are on v1

- **Secrets from files**: any variable can come from `NAME_FILE` (Docker and Kubernetes secrets). Setting
  both is an error.
- **Key rotation** for files: `DOCUMENT_ENCRYPTION_KEY="k2:<hex>,k1:<hex>"` (the first key encrypts), a
  key id in the file header and `LocalStorage.Reencrypt`. A single 64-hex key keeps the v0.1.0 file
  format. A keyring writes a new format that v0.1.0 cannot read.
- **Bus metrics** appear on every service (`bus_published_total`, `bus_handled_total`,
  `bus_handler_duration_seconds`); add them to your dashboards.
- **Tracing**: pass `otlp.New()` to `service.With` and set the `OTEL_*` variables.
- **Issuer**: set `JWT_ISSUER` on auth and later on the verifiers, a different value for each environment
  ([configuration.md](configuration.md#access-tokens)).
- **Pagination**: `httpx.PageFrom` and `httpx.WritePage`.

## Where to look when something fails

| Symptom | Cause |
|---|---|
| Service stops at start-up with `JWT_SECRET was removed in v1` (or `GATEWAY_SECRET`, `INTERNAL_SERVICE_TOKEN`) | Step 5 or 6: remove the variable |
| `JWT_SIGNING_KEYS is required outside dev`, `OTP_KEY is required outside dev` | auth is missing the keys of step 5 |
| `JWT_PUBLIC_KEYS or JWT_JWKS_URL is required` | a verifier has no keys (step 5, point 3) |
| 401 on `/internal/...` between services | the caller's certificate is missing or its name is not on the route's list |
| 403 on `/internal/...` | the caller is the gateway, or its certificate name is not allowed |
| Public routes of a service answer 401 behind the gateway | the gateway's certificate name differs from `GATEWAY_IDENTITY` |
| Every request denied by rate limits after an upgrade | no `ratelimit.Store`: the service passes no Redis driver (step 3) |
| `jwt: revocation store not configured` | no `kv.Store`: add `redis.New(...)` to `service.With` |
| Service stops at start-up with `REDIS_URI must use TLS` or `MONGO_URI must use TLS` | step 3: turn TLS on, or allow plaintext explicitly |
| `REDIS_URI is not valid` | the URI has a typo; earlier versions tried to connect to it as an address |
| `REDIS_URI` set but nothing connects | the service does not pass the Redis driver (step 3) |
