# Architecture

## Layers

```
┌─────────────────────────── your system ───────────────────────────┐
│  your services (generated once by weft, then yours)               │
│      orders · billing · ...                                       │
└──────────┬───────────────────────────────────────┬────────────────┘
           │ import                                │ run next to
┌──────────▼──────────────────────────┐  ┌─────────▼─────────────────┐
│ kit (the framework)                 │  │ ready services            │
│  service · config · auth · bus · kv │  │  gateway · auth ·         │
│  pubsub · ratelimit · svcclient ·   │◀─┤  notification             │
│  ws · obs · httpx · tlsx …          │  │  (configured, not copied) │
└──────────▲──────────────────────────┘  └───────────────────────────┘
           │ implement the kit's interfaces
┌──────────┴──────────────────────────┐
│ drivers (one module each)           │
│  redis · mongo · …                  │
└─────────────────────────────────────┘
```

* **The kit is the framework.** Small building blocks are library code: a fix reaches every service
  at the next version bump. The kit imports no database, cache or broker client.
* **Drivers bring infrastructure.** Each is its own module behind the kit's capability interfaces,
  so a service compiles only the clients it uses and a new backend is a new module.
  See [Capabilities and drivers](drivers.md).
* **Big capabilities are services.** Gateway, auth and notification run as they are, configured by
  environment. A system that needs different behaviour adds an option to the service, never a fork.
* **Business code is generated once and then owned.** `weft new service` produces a working service
  with a passing test; from then on it is yours.

## A service's life

```
configure ──▶ open drivers ──▶ setup ──▶ start ──▶ … serve … ──▶ shutdown
   │               │              │          │                      │
 env + every   connect, add    your       HTTP, gRPC,         readiness fails, drain,
 driver read;  readiness,      routes,    admin listener      listeners stop, bus stops,
 all errors    provide         consumers,                     drivers close in reverse
 at once       capabilities    clients
```

`service.Main` runs this, plus two flags for containers: `-check-env` runs the start-up configuration checks (settings, TLS files, driver settings, the bus
driver) without connecting, and exits, `-healthcheck` probes the local `/healthz`.

## Rules the kit enforces

1. **Production is the default.** Only `APP_ENV=local|test` relaxes anything (ADR 0004).
2. **Fail closed.** When a store cannot answer, token revocation and rate limits deny the request
   instead of skipping the check.
3. **Mutual TLS between services outside dev**, on HTTP and gRPC, inbound and outbound
   (`tlsx.ServerConfig`, `tlsx.ClientConfig`). Only the gateway's public listener is exempt.
4. **Callers are identified by their certificates** (ADR 0007): public routes accept only the
   gateway's, internal routes only the services they name. Shared header secrets are for dev.
5. **Only the token issuer can sign** (ADR 0006): services verify Ed25519 tokens with public keys.
6. **Errors to clients are sanitized** (`httpx.WriteSafeError`): a stable code and a request id, the
   details only in the server log.
7. **Every configuration problem is reported at start-up, at once**, and secret values never appear
   in messages; secrets can come from files (`NAME_FILE`).

## Communication

| Need | Use | Delivery |
|---|---|---|
| Ask another service and wait | `svcclient` (HTTP/JSON) or `drivers/grpc` | Synchronous; retried only when safe |
| Tell other services something happened | `bus` | At least once per consumer group; dead letters after N attempts |
| Notify every instance right now | `pubsub` | At most once; nothing stored |
| Push to connected users | `ws` hub or the notification service | Best effort, real time, across instances |

Bus handlers must be idempotent: a message can arrive twice after a crash or a retry. Use
`Message.ID` or a business key to deduplicate.

Request ids flow through all of them, so one request can be followed across services in the logs. With
the `otlp` driver, W3C trace context flows too and the request shows up in a tracing backend.

## Observability

Every service exposes `/metrics` (Prometheus text format: HTTP, gRPC and bus metrics), `/healthz`
(liveness) and `/readyz` (readiness, including each driver's check). On shutdown, readiness fails
first, then listeners drain, then consumers stop and running bus handlers finish.

Spans are created through the OpenTelemetry API for HTTP, gRPC and service calls (bus messages carry the trace context); the
`otlp` driver exports them to a collector.

## After 1.0

The scope of v1.0.0 is closed. Nothing below is part of it, none of it blocks the release, and none
of it is promised for a date. These are the only items on the roadmap; adding one for 1.0 needs the
owner's decision.

* More drivers (PostgreSQL, NATS, Kafka), one module each, as they are needed. A new driver is a new
  module that passes the conformance suites (ADR 0005); any change it needs in the kit is an addition
  made under the compatibility policy. v1.0 ships the `redis`, `mongo` and `otlp` drivers and the
  in-memory implementations.
* Protocol Buffers code generation in `weft` (for example `weft new proto` on top of buf). v1.0
  services can use gRPC with protobuf code generated outside weft.
* A Flutter client package (auth, API client, theme).

What v1.x guarantees for everything that is in scope is set by the [v1 compatibility policy](COMPATIBILITY.md).
Shipping one of the items above later is an addition, not a breaking change.

Security details: [SECURITY.md](SECURITY.md). Decisions: [adr/](adr/).
