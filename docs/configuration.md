# Configuration

Everything is read from the environment. A service reports every problem at start-up in one message,
never printing a secret; run it with `-check-env` to run the same checks (settings, TLS files, driver
settings, the event bus driver) without connecting to anything, and exit (see [`-check-env`](#-check-env)).

This page is the environment-variable contract of v1 ([COMPATIBILITY.md](COMPATIBILITY.md), section
2.2). `TestEnvironmentContract` in `kit/config` parses the kit, the drivers and the ready services and
fails when a variable is read but not listed here (in the section of whatever reads it), when a listed
variable is no longer read, or when a constant default differs from the Default column.

**Any variable can come from a file**: when `NAME` is unset and `NAME_FILE` names a file, the file's
content (without the trailing newline) is the value. Mount secrets that way (Docker secrets,
Kubernetes secret volumes) instead of putting them in the environment. Setting both is an error.

`APP_ENV=local` or `APP_ENV=test` is **dev**. Any other value, including unset or a typo, is
**production**, where plain HTTP between services, missing mTLS, Redis or MongoDB without TLS, weak secrets
and missing `Required` drivers stop the service.

## Every service

| Variable | Default | Meaning |
|---|---|---|
| `APP_ENV` | production | `local` \| `test` \| anything else = production |
| `PORT` | `8080` | HTTP listener |
| `GRPC_PORT` | `9090` | gRPC listener of `drivers/grpc`, opened only when the service calls `Server()` |
| `ADMIN_PORT` | `9100` | Probes and metrics of an internet-facing service (`PublicListener`); keep internal |
| `HTTP_READ_TIMEOUT` | `60s` | Bound on reading one request, body included |
| `HTTP_WRITE_TIMEOUT` | `60s` | A client that accepts no data for this long is disconnected; it does not bound a response that keeps moving. `0` turns it off |
| `HTTP_MAX_CONNECTIONS` | `0` | Connections open at once on the HTTP listener, WebSockets included; more wait. `0` = no limit. `ADMIN_PORT` is never limited, but a service without one answers its probes on this listener |
| `TLS_CERT_PATH`, `TLS_KEY_PATH`, `TLS_CA_PATH` | | Mutual TLS files; required outside dev |
| `PUBLIC_TLS_CERT_PATH`, `PUBLIC_TLS_KEY_PATH` | | TLS of a `PublicListener` (else plain, behind a terminator) |
| `GATEWAY_IDENTITY` | `gateway` | Certificate name of the gateway; `BehindGateway` services accept public routes only from it |
| `<SERVICE>_URL` | | Base URL of another service, read by `s.Client("<service>")` (`user-service` → `USER_SERVICE_URL`) |
| `<SERVICE>_GRPC` | | Address of another service, read by `(*grpc.Driver).Dial("<service>")` from `drivers/grpc` |
| `JWT_ISSUER` | | The `iss` claim an end-user token must carry, for services that verify tokens (`s.TokenVerifier()`); unset: not checked |
| `LOG_LEVEL` | `info` | `debug` \| `info` \| `warn` \| `error` |
| `SHUTDOWN_TIMEOUT` | `20s` | Graceful shutdown bound: `DRAIN_DELAY`, then in-flight requests, then running bus handlers. What still runs is then cancelled |
| `DRAIN_DELAY` | `5s` (`0` in dev) | Wait after readiness fails before listeners close |

Secrets (`*_SECRET`, `*_TOKEN`, keys) must be at least 32 bytes and not a placeholder outside dev.
Credentials that are not shared passwords (a service-account JSON, an FCM or APNs key) are read
with `s.Env.Blob` or `s.Env.OptionalBlob`, which skip that rule; usually mounted as `NAME_FILE`.
Every value read as a secret or a blob is kept out of `Env` errors, and `s.Env.Redact(text)` strips
them from text before it is logged.

Service-specific settings are read in `setup` through `s.Env`, with the same rules.

Outside dev every service needs a certificate from the internal CA whose first DNS SAN (or CN) is its
name: that is how services identify each other (see [Security](SECURITY.md)).

### Removed in v1

These belonged to the legacy auth modes removed before v1 ([ADR 0010](adr/0010-remove-legacy-auth-modes.md)).
A service that finds one set refuses to start, in dev too, and names the replacement.

| Variable | Replacement |
|---|---|
| `JWT_SECRET` | Ed25519 tokens: `JWT_SIGNING_KEYS` on the issuer, `JWT_PUBLIC_KEYS` or `JWT_JWKS_URL` on verifiers |
| `GATEWAY_SECRET` | The gateway is identified by its certificate (`GATEWAY_IDENTITY`) |
| `INTERNAL_SERVICE_TOKEN` | Services are identified by their certificates (`ServicesOnly`) |
| `JWT_ALGORITHM` | Tokens are Ed25519 only; `EdDSA` is tolerated, any other value refuses to start |

## `-check-env`

`<service> -check-env` runs the start-up checks (shared settings, removed variables, TLS files, driver
settings, the event bus driver and the service's own settings) without connecting to anything:

| Exit code | Meaning | Output |
|---|---|---|
| `0` | Every check passed | stdout: exactly `check-env: ok` |
| `1` | At least one problem | stderr: one `check-env: <problem>` line per problem, every problem listed; stdout empty |
| `2` | Bad command line (unknown flag) | stderr: the flag package's usage message; no check ran |

A problem names the variable, never its value. The exit codes and the `check-env: ` line prefix are
covered by the v1 contract ([COMPATIBILITY.md](COMPATIBILITY.md), section 2.9); the wording of a
problem is not.

## Access tokens

A service that verifies end-user tokens (`s.TokenVerifier()`) reads one of:

| Variable | Meaning |
|---|---|
| `JWT_PUBLIC_KEYS` | `"kid:base64(public key),..."`: fixed Ed25519 keys, no network |
| `JWT_JWKS_URL` | The issuer's key set (for example `https://auth:8080/internal/jwks`), fetched over mutual TLS, cached, refreshed when stale or when a token names a new key; https outside dev |

It also reads `JWT_ISSUER` (see [Every service](#every-service)). Set it on `auth` first; verifiers can
require it once the access tokens issued before that have expired.

`go run ./tools/weft keys` prints a new key pair in these formats.

## Drivers

Each driver reads its own variables; they apply only to services that use the driver.

| Driver | Variable | Default | Meaning |
|---|---|---|---|
| redis | `REDIS_URI` | | `rediss://[user:password@]host:port/db` (TLS), `redis://...` or `host:port` (plaintext). Anything else is refused |
| redis | `REDIS_SENTINEL_ADDRS` | | Comma-separated Sentinel addresses (failover mode). `REDIS_URI` then gives the user, password, database and TLS (its host is not used) |
| redis | `REDIS_SENTINEL_MASTER_NAME` | `mymaster` | Sentinel master |
| redis | `REDIS_PASSWORD`, `REDIS_SENTINEL_PASSWORD` | URI password | Sentinel credentials |
| redis | `REDIS_ALLOW_PLAINTEXT` | `false` | `true` allows a connection without TLS outside dev, for a network you trust |
| mongo | `MONGO_URI` | | Connection string; outside dev with `tls=true` or `mongodb+srv://` |
| mongo | `MONGO_DATABASE` | service name, `-` → `_` | Database |
| mongo | `MONGO_ALLOW_PLAINTEXT` | `false` | `true` allows a connection without TLS outside dev, for a network you trust |
| otlp | `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | | Full URL of the traces endpoint, or |
| otlp | `OTEL_EXPORTER_OTLP_ENDPOINT` | | Base URL; `/v1/traces` is appended |
| otlp | `OTEL_EXPORTER_OTLP_HEADERS` | | `key=value,...` on every export (API keys) |
| otlp | `OTEL_EXPORTER_OTLP_INSECURE` | `false` | `true` allows a plain-http endpoint outside dev |
| otlp | `OTEL_SERVICE_NAME` | service name | Resource name of the traces |
| otlp | `OTEL_TRACES_SAMPLER_ARG` | `1` | Share of new traces kept (0..1) |

## File storage (`kit/storage`)

| Variable | Meaning |
|---|---|
| `DOCUMENT_ENCRYPTION_KEY` | One 64-hex key, or a keyring `"k2:<hex>,k1:<hex>"` (the first encrypts, all decrypt) plus optionally one key without an id for files written before the keyring; random per process in dev |

## Ready services

### gateway

| Variable | Default | Meaning |
|---|---|---|
| `ROUTES` | required | `"/auth/=http://auth:8080,/orders/=http://orders:8080"`; the longest prefix wins |
| `API_PREFIX` | | Public prefix removed before routing (for example `/api/v1`) |
| `CORS_ORIGINS` | | Allowed browser origins |
| `RATE_LIMIT_PER_MIN` | `300` | Requests per IP per minute (an IPv6 client counts by its /64; `0` disables) |
| `TRUSTED_PROXIES` | | IPs or CIDR ranges (`10.0.0.0/8,172.16.0.0/12`) of every proxy in front, whose `X-Forwarded-For` is believed; the client is the rightmost address not listed ([gateway.md, G6](gateway.md)); an invalid entry fails startup |

### auth

| Variable | Default | Meaning |
|---|---|---|
| `JWT_SIGNING_KEYS` | required outside dev | `"kid:base64(seed),..."` Ed25519 keys; the first signs, all verify; random per process in dev |
| `JWT_ISSUER` | | `iss` claim of the access tokens; name the environment, for example `https://auth.example.com`. Setting or changing it makes `auth` refuse the access tokens issued before, so clients refresh once |
| `OTP_KEY` | required outside dev | Keys the one-time-code hashes and signs refresh tokens and their stored records; random per process in dev |
| `INTERNAL_CALLERS` | no other service | Certificate names (comma separated) allowed on `/internal/users/`: read a user, change a role, sign a user out. Never the gateway. `/internal/jwks` stays open to every service |
| `ACCESS_TTL` | `15m` | Access-token lifetime (5 min to 24 h) |
| `REFRESH_TTL` | `720h` | Refresh-token lifetime |
| `OTP_CHANNELS` | `email,phone` | Sign-in channels |
| `OTP_TTL` | `5m` | Code lifetime (at most `15m`) |
| `OTP_MAX_ATTEMPTS` | `5` | Wrong codes before a code is burned (1 to 10) |
| `DEFAULT_ROLE` | `user` | Role of new users |
| `EMAIL_PROVIDER` | `log` | `log` (dev only) \| `resend` with `RESEND_API_KEY`, `EMAIL_FROM` |
| `RESEND_API_KEY` | required with `resend` | Resend API key |
| `EMAIL_FROM` | required with `resend` | Sender address of the code emails |
| `SMS_PROVIDER` | `log` | `log` (dev only) \| `webhook` with `SMS_WEBHOOK_URL` (https), `SMS_WEBHOOK_TOKEN` |
| `SMS_WEBHOOK_URL` | required with `webhook` | Where codes are posted; https outside dev |
| `SMS_WEBHOOK_TOKEN` | | Sent as `Authorization: Bearer`; secret rules apply when set |

### notification

| Variable | Default | Meaning |
|---|---|---|
| `JWT_PUBLIC_KEYS` or `JWT_JWKS_URL` | one required | Verifies user tokens (see Access tokens) |
| `WS_ORIGINS` | | Browser origins allowed to open the WebSocket |
| `INTERNAL_CALLERS` | no other service | Certificate names (comma separated) allowed on `POST /internal/notifications`. Never the gateway |

The ready services use the redis driver (all of them; the gateway only for rate limits) and the mongo
driver (auth, notification), both `Required` outside dev.
