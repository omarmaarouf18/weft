<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/brand/wordmark-dark.svg">
  <img src="docs/brand/wordmark.svg" alt="weft" height="72">
</picture>

# weft

> In weaving, the weft is the thread that runs across and binds the lengthwise threads into one
> cloth. This framework does that for services.

weft is a Go framework for microservices. It gives every service the same production-shaped
skeleton (configuration, security, observability, messaging, graceful shutdown) and stays out of the
way of the code that is actually yours.

- **Stack-neutral core.** The kit declares what a service needs from infrastructure as interfaces
  (event bus, key-value store, pub/sub, rate-limit store) and ships an in-memory implementation of
  each. Databases, caches and brokers are **drivers**, separate modules you plug in.
- **Secure by default.** Anything that is not `APP_ENV=local|test` is production: mutual TLS between
  services, which identify each other by certificate with per-route allow lists; Ed25519 access
  tokens that only the issuer can sign, with key rotation; rotating file-encryption keys; secrets
  from files; sanitized errors; checks that fail closed.
- **Batteries you can leave in the box.** Ready-made gateway, auth and notification services run as
  they are, configured by environment, when you need them.
- **One call to a running service.** `service.Main` wires everything; a generator scaffolds new
  services with a passing test.

## A service

```go
func main() {
    db := mongo.New(mongo.Required())

    service.Main("orders", func(s *service.Service) error {
        orders := db.Database().Collection("orders")
        s.HandleFunc("GET /orders/{id}", getOrder(orders))
        return s.Subscribe("users.deleted", onUserDeleted(orders))
    }, service.With(redis.New(redis.Required()), db))
```

From the environment, weft wires structured logs, request ids, panic recovery, body limits,
`/healthz` `/readyz` `/metrics`, opt-in tracing over HTTP, gRPC and the bus (`drivers/otlp`), mTLS on every
listener and outbound call outside dev, a gRPC server when you register one, and graceful shutdown.
The drivers connect, report readiness and close in order.

In dev (`APP_ENV=local|test`) a capability no driver provides falls back to its in-memory
implementation, so a service whose own store has an in-memory twin (as in the example below) runs
and tests on a laptop with no infrastructure at all.

A complete example with authentication, persistence and events in both directions:
[`examples/orders`](examples/orders/main.go).

## What is in the repository

| Part | What it is | Module |
|---|---|---|
| **kit** | The framework: service bootstrap and the building blocks | `github.com/omarmaarouf18/weft/kit` |
| **drivers** | Infrastructure behind the kit's interfaces | `.../drivers/redis`, `.../drivers/mongo`, `.../drivers/otlp`, `.../drivers/grpc` |
| **services** | Ready services, run as they are | binaries / images |
| **weft CLI** | Generator for new services; keys, secrets, and bus dead letters (`weft dlq`) | `go install github.com/omarmaarouf18/weft/tools/weft@vX.Y.Z`, or `go run ./tools/weft` here |

### Capabilities and drivers

| Capability | Interface | In memory (core) | Redis | MongoDB |
|---|---|---|---|---|
| Durable events | `bus.Bus` | ✓ | ✓ Streams | |
| Values with a lifetime | `kv.Store` | ✓ | ✓ | |
| Broadcast to every instance | `pubsub.PubSub` | ✓ | ✓ Pub/Sub | |
| Rate limits and lockouts | `ratelimit.Store` | ✓ | ✓ Lua | |
| Database handle | driver API | | | ✓ |

The `otlp` driver exports traces to any OpenTelemetry collector.

Every implementation passes the same conformance suite (`bustest`, `kvtest`, `pubsubtest`,
`ratelimittest`), so a new driver is correct when its suite is green.
[Capabilities and drivers](docs/drivers.md) explains how to choose, combine and write them.

### kit packages

| Package | Purpose |
|---|---|
| `service` | Bootstrap (`service.Main`), lifecycle, drivers (`service.With`) |
| `config` | Typed environment reading that reports every problem at once; secret strength rules |
| `bus` | Durable events: consumer groups, retries, dead letters, at-least-once |
| `kv` | Key-value store with lifetimes, atomic take and replace |
| `pubsub` | Broadcast to every instance, at most once |
| `ratelimit` | Rate limits and failed-attempt lockouts, fail closed |
| `auth/jwt` | Ed25519 access tokens with key ids, JWKS, rotation; sessions, tenants; revocation by token, session or user |
| `auth` | Middleware: caller identity from certificates (`ServicesOnly`, `FromGateway`), end-user JWT with roles |
| `svcclient` | Service-to-service HTTP: mTLS, request id and trace, retries, circuit breaker |
| `drivers/grpc` | gRPC server and client (own module, opt-in with `service.With`): mTLS and certificate identity, tracing, metrics, recovery, health, retries |
| `ws` | WebSocket hub: rooms, per-user delivery, cross-instance fan-out, disconnect on revocation |
| `obs` | Prometheus metrics (HTTP, gRPC, bus), OpenTelemetry propagation, liveness and readiness |
| `httpx` | Middleware, safe errors, request ids, security-event auditor |
| `tlsx` | TLS loading and the transport policy (mutual TLS outside dev) |
| `logx` | Structured logging with secret redaction |
| `testutil` | Test helpers |
| `storage`, `redact`, `passwordpolicy` | **Experimental**, outside the v1 promise: encrypted local file storage with key rotation, URI and token redaction, a password strength rule |

### Ready services

| Service | Routes (behind the gateway, `/api/v1` prefix) | Notes |
|---|---|---|
| `services/gateway` | everything | `ROUTES`, CORS, per-IP rate limit, strips internal headers, blocks `/internal/`, streams SSE and WebSockets |
| `services/auth` | `/auth/otp/request`, `/auth/otp/verify`, `/auth/refresh`, `/auth/logout`, `/auth/me` | One-time codes by email or SMS (`OTP_CHANNELS`); refresh-token rotation; `users.created` event |
| `services/notification` | `/notifications`, `/notifications/{id}/read`, `/notifications/read-all`, `/notifications/ws` | Stores and pushes live; other services send through `/internal/notifications` or the `notifications.send` topic |

The ready services ship with the Redis and MongoDB drivers. Each documents its endpoints and
variables at the top of its `main.go`.

## Release channels

weft publishes two release channels:

### Stable (`main`)

Stable releases are tagged `vX.Y.Z` (e.g., `v1.0.0`). They are the only versions covered by the
[compatibility policy](docs/COMPATIBILITY.md).

```sh
go get github.com/omarmaarouf18/weft/kit@v1.0.0
go get github.com/omarmaarouf18/weft/drivers/redis@v1.0.0
```

Images: `ghcr.io/omarmaarouf18/weft-<service>:1.0.0`, `:1.0`, `:latest`

### Beta (`dev`)

Every merge to `dev` that passes CI automatically publishes a beta prerelease when enabled.
Beta tags are `vX.Y.Z-beta.N` (e.g., `v1.0.0-beta.1`, `v1.0.0-beta.2`). **Betas are not covered
by the compatibility promise**; they are the surface under test.

```sh
go get github.com/omarmaarouf18/weft/kit@v1.0.0-beta.1
go get github.com/omarmaarouf18/weft/drivers/redis@v1.0.0-beta.1
```

Images: `ghcr.io/omarmaarouf18/weft-<service>:beta` (moving), `:1.0.0-beta.1` (immutable),
`:sha-<short>`

> **Note:** Before the first stable release, `@dev` resolves to a pseudo-version but driver
> modules require placeholder kit versions, so it may only work for `kit`. The supported path
> is `@vX.Y.Z-beta.N`.

## Quick start

```sh
cp deploy/.env.example deploy/.env
docker compose -f deploy/docker-compose.yml --env-file deploy/.env up --build

curl -X POST localhost:8080/api/v1/auth/otp/request -d '{"channel":"email","destination":"me@example.com"}'
# in dev the code is printed in the auth service log (code_dev_only)
curl -X POST localhost:8080/api/v1/auth/otp/verify  -d '{"channel":"email","destination":"me@example.com","code":"123456"}'
curl localhost:8080/api/v1/auth/me -H "Authorization: Bearer <access_token>"
```

A new service:

```sh
go run ./tools/weft new service billing   # here: services/billing + compose + gateway route
weft new service billing                  # elsewhere, after go install: ./billing, its own module
```

[Getting started](docs/getting-started.md) walks through both, then testing and deployment.

## Documentation

| | |
|---|---|
| [Getting started](docs/getting-started.md) | First service, local run, tests |
| [Architecture](docs/ARCHITECTURE.md) | Layers, lifecycle, communication, observability |
| [Capabilities and drivers](docs/drivers.md) | The interfaces, choosing drivers, writing one |
| [Configuration](docs/configuration.md) | Every environment variable |
| [Security](docs/SECURITY.md) | Trust boundaries, tokens, fail-closed rules |
| [Operations](docs/OPERATIONS.md) | Ports, probes, metrics, production checklist |
| [Compatibility](docs/COMPATIBILITY.md) | What v1.x promises not to break, deprecation, supported versions |
| [Methodology](docs/METHODOLOGY.md) | How far each part is proven, and the process from an idea to support |
| [Outside trial](docs/OUTSIDE_TRIAL.md) | Try weft on your own servers and measure it |
| [Support](docs/SUPPORT.md) | Report a problem, and what happens to it |
| [Upgrading from v0.1.0](docs/UPGRADING.md) | Every breaking change since v0.1.0, step by step |
| [Decisions](docs/adr/) | Architecture decision records |
| [Dependencies](docs/DEPENDENCIES.md) | Direct dependencies, why each, and the pin rules |
| [Contributing](CONTRIBUTING.md), [Workflow](docs/WORKFLOW.md), [CI/CD](docs/CI_CD_AND_HOOKS.md) | Working on weft itself |

## License

weft is released under the [MIT License](LICENSE).
