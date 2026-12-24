# Capabilities and drivers

weft separates **what** a service needs from infrastructure from **which** infrastructure provides
it. The kit defines the what as small interfaces, the *capabilities*. Drivers provide the which.

## Capabilities

| Capability | Interface | Guarantee | Used by |
|---|---|---|---|
| Durable events | `bus.Bus` | At least once per consumer group; instances of a group share work; retries, then a dead-letter stream | `s.Publish`, `s.Subscribe`, your consumers |
| Values with a lifetime | `kv.Store` | Get / Set / Delete with TTL; `Take` is atomic (exactly one concurrent caller wins); `Replace` keeps the lifetime | `jwt` revocation (and its store generation marker, [SECURITY](SECURITY.md#revocation-store)), the auth service's codes and refresh tokens |
| Broadcast | `pubsub.PubSub` | Every instance, at most once, nothing stored; order kept per publisher and channel | `ws` fan-out, account events from `jwt` |
| Rate-limit store | `ratelimit.Store` | Atomic count-and-lock per key across instances | `ratelimit` limiters, the gateway, auth |

`bus` and `pubsub` are deliberately different: use `bus` for anything that must not be lost (an
order was paid), `pubsub` for notices that only matter to whoever is listening now (a message for a
connected socket, "close this user's connections").

A service that delivers a message locally and then publishes it for the other instances subscribes
with `pubsub.SubscribeSkipOwn(ctx, s.PubSub, h, channels...)`: messages published through the same
`PubSub` value are left out, nothing is added to the payload, so older instances and other
languages on the same channels keep working. It is an optional method (`pubsub.OwnSkipper`);
`pubsub.NewMemory` and the Redis driver implement it, and `pubsubtest.RunSkipOwn` checks it.

Each capability ships an **in-memory implementation in the core** (`bus.NewMemory`, `kv.NewMemory`,
`pubsub.NewMemory`, `ratelimit.NewMemoryStore`). They have the same semantics within one process and
are what tests and local runs use.

## Giving a service its drivers

```go
db := mongo.New(mongo.Required())
service.Main("orders", setup(db), service.With(redis.New(redis.Required()), db))
```

At start-up the service:

1. calls `Configure` on every driver, which reads its own environment and reports problems with the
   rest of the configuration, all at once;
2. calls `Open` on each driver in order: it connects, adds its readiness check to `/readyz`, registers
   its shutdown, and offers capabilities with `s.Provide`;
3. fills what is still missing (below), then runs your `setup`.

At shutdown, readiness fails first, listeners drain, the bus stops and running handlers finish, then
drivers close in reverse order. All of it shares `SHUTDOWN_TIMEOUT`. A bus driver that implements the
optional `bus.Drainer` is told that bound (check it with `bustest.RunDrain`); any other is closed with
`Close`, which should let running handlers finish too.

Capabilities land on the service: `s.Bus`, `s.KV`, `s.PubSub`, `s.Limits`. `s.ProvidedBy("bus")` names
the driver behind one. Two drivers offering the same capability is a start-up error, never a silent
override.

### How capabilities grow

The exported `service.Driver` interface and existing capability interfaces (`bus.Bus`, `kv.Store`,
`pubsub.PubSub`, `ratelimit.Store`) are stable contracts: kit will not add methods to them during v1.x.
A new behavior that extends an existing capability, or `service.Driver` itself, is a separate optional
interface. A driver may implement it without changing its existing interface implementation, and
callers discover it with a type assertion (the service does the same for optional `Driver`
interfaces). Optional interfaces are supported only when the concrete driver provides them; callers
must handle the interface being absent.

```go
if r, ok := bus.Unwrap(s.Bus).(bus.DeadLetterReplayer); ok { // hypothetical optional interface
	err = r.ReplayDeadLetters(ctx, "orders")
} else {
	// the driver predates it: fall back or report that replay is unavailable
}
```

The kit instruments `s.Bus`, so bus optional interfaces must be asserted on the implementation returned
by `bus.Unwrap(s.Bus)`, not on `s.Bus` itself. `bus.Unwrap` removes the kit's instrumentation wrapper
and otherwise returns the bus unchanged. Calls on the unwrapped bus skip the instrumentation and are not
counted in the `bus_*` metrics, so keep `Publish` and `Subscribe` on `s.Bus`. The kit does not wrap
`s.KV`, `s.PubSub`, or `s.Limits` during v1.x: each holds exactly the value its driver provided, so
callers may assert optional interfaces directly on those values.

A genuinely new top-level capability adds a field to `service.Capabilities` and `service.Service`,
with the corresponding handling in `Service.Provide`. New configuration may also add fields to
`service.Config`. These are additive exported-struct changes; consumers must use keyed struct literals
and must not depend on the exact set of fields. Both structs stay comparable, so a new field is never a
slice, map or function. Existing `Service` fields are not renamed or removed in v1.x. New capabilities
remain optional unless a caller or service explicitly checks for them.

Optional interfaces that exist today: `service.Provider` on a driver (what it will provide, known
before it connects) and `kv.BatchGetter` on a `kv.Store` (read several keys in one request; use
`kv.GetMany`, which falls back to one `Get` per key; the suite is `kvtest.RunGetMany`), and
`kv.SetNXer` on a `kv.Store` (store a key only if it is absent, atomically, for idempotency keys and
in-flight locks; use `kv.SetNX`, which returns `kv.ErrNoSetNX` for a store without it; the suite is
`kvtest.RunSetNX`).

Conformance checks for a new optional interface come as a separate helper (for example a
`bustest.RunDeadLetterReplay` next to `bustest.Run`) that skips when the driver does not implement the
interface. A driver that passes `bustest.Run` today keeps passing it in v1.x.

See [ADR 0009](adr/0009-extensible-driver-contracts.md) for the compatibility decision and its limits,
[ADR 0005](adr/0005-stack-neutral-core-and-drivers.md) for why capabilities are interfaces, and
[ADR 0008](adr/0008-v1-compatibility-policy.md) for what v1.x promises.

### When no driver provides a capability

| | Dev (`APP_ENV=local\|test`) | Production |
|---|---|---|
| `s.Bus` | in-memory, with a warning | the service **refuses to start**; `service.WithoutBus()` opts a service that never publishes or subscribes out, and its `s.Bus` then returns `service.ErrNoBus` |
| `s.KV`, `s.PubSub`, `s.Limits` | in-memory stand-ins, with a warning | `nil` |
| `jwt.New` without a store | allowed (revocation skipped) | refuses to start |
| rate limiters without a store | n/a (stand-in) | deny every request (fail closed) |
| `ws` hub without pub/sub | local delivery | local delivery only (one instance) |

Mark a driver `Required()` when the service must not run without it: outside dev its missing settings
then stop the service at start-up.

The in-process bus keeps events in memory, so outside dev it would lose every event on restart and
never reach another instance. That is why a production service without a bus driver does not start
rather than start with a warning. A driver can let the service (and `-check-env`) know before it
connects by implementing the optional `service.Provider` (`Provides() []string`, called after
`Configure`). A driver without it is assumed able to provide anything, and the bus is checked after
`Open`.

### Combining drivers

A driver can offer a subset of what it supports, so capabilities can come from different systems:

```go
service.With(
    redis.New(redis.Required(), redis.Provide(redis.CapKV, redis.CapPubSub, redis.CapLimits)),
    nats.New(nats.Required()), // a driver that provides only the bus
)
```

### Databases

A database driver hands the service a connection and provides no capability: your queries belong in
your service, behind an interface of your own with an in-memory twin for tests (see
`examples/orders`). `db.Database()` is nil until start-up, and stays nil in dev when the driver is not
`Required` and not configured, which is how the example falls back to memory.

## Shipped drivers

### `drivers/redis`

Provides all four capabilities over one client.

| | |
|---|---|
| Environment | `REDIS_URI`, or Sentinel: `REDIS_SENTINEL_ADDRS` (comma-separated), `REDIS_SENTINEL_MASTER_NAME` (default `mymaster`), `REDIS_PASSWORD`, `REDIS_SENTINEL_PASSWORD`; `REDIS_ALLOW_PLAINTEXT` |
| TLS | `rediss://` in `REDIS_URI`, also with Sentinel (it then covers the Sentinels too). Required outside dev unless `REDIS_ALLOW_PLAINTEXT=true` |
| Options | `Required()`, `Provide(CapBus, CapKV, CapPubSub, CapLimits)`, `WithClient(c)` (use your client; the driver does not close it), `BusMaxLen(n)` (cap each bus stream and dead-letter stream at about n entries, default 100000; see [Bus retention](OPERATIONS.md#bus-retention)) |
| Access | `Client()` for commands the capabilities do not cover |
| Standalone | `NewBus`, `NewKV`, `NewPubSub`, `NewLimits` build a capability over any `*redis.Client` |
| Keys | bus: `bus:<topic>`, `bus:<topic>:dlq`; rate limits: `ratelimit:count:<key>`, `ratelimit:lockout:<key>`; kv: your keys |
| Metrics | `bus_consumer_pending`, `bus_consumer_lag`, `bus_stream_length`, `bus_dead_letters` per subscribed topic and group, read every 15 s ([OPERATIONS.md](OPERATIONS.md#metrics-prometheus-text-format)); `Bus.Backlog` returns the same numbers |
| Needs | Redis 6.2 or later (`GETDEL`, `SET ... KEEPTTL`); Redis 7 for `bus_consumer_lag` (older servers report -1) |
| Connections | the client's pool (10 per CPU, or `?pool_size=` in the URI) serves every call; each bus subscription also has one connection of its own to wait for messages on, so any number of subscriptions leaves the pool free. With Sentinel these belong to a second client that follows failovers too |
| Buffers | 4 KiB read and write per pooled connection, 16 KiB per pipeline connection (go-redis defaults to 32 KiB and 128 KiB); a larger reply is still read in full. Override in the URI: `?read_buffer_size=32768&write_buffer_size=32768` |
| Tests | miniredis always; a real Redis 7 when `TEST_REDIS_URI` is set (CI), which the tests flush |

### `drivers/grpc`

A gRPC server and gRPC clients with the kit's rules: mutual TLS and certificate identity outside dev,
request ids and trace context, panic recovery, metrics and the standard health service. It is its own
module, so a service that does not use gRPC links neither gRPC nor protobuf (about 11.6 MiB). It provides
no capability; it implements `service.Listener`, so its listener opens in `Start` and drains in `Shutdown`.

```go
g := grpc.New()
service.Main("orders", func(s *service.Service) error {
	pb.RegisterOrdersServer(g.Server(), impl) // the listener opens only if Server was called
	conn, err := g.Dial("user-service")       // reads USER_SERVICE_GRPC
	...
}, service.With(g))
```

| | |
|---|---|
| Environment | `GRPC_PORT` (default 9090), `<NAME>_GRPC` for each `Dial` target |
| Callers | any service of the internal CA except the gateway; `grpc.New().AllowServices("billing")` admits only the named ones, as `s.ServicesOnly("billing")` does for HTTP |
| Packages | `drivers/grpc` (the driver), `drivers/grpc/grpcx` (server and client builders, interceptors) |

### `drivers/otlp`

Turns tracing on and exports it over OTLP/HTTP with JSON encoding. Tracing is opt-in: the kit links no
tracing library, and `otlp.New()` installs the hooks (`obs.UseTracing`) that add server spans to HTTP
handlers, client spans to `obs.Transport` and service clients, and W3C trace context to bus headers. It
provides no capability; it installs the OpenTelemetry TracerProvider and flushes it at shutdown. A
service without it pays nothing for tracing (about 1.9 MiB less binary and 34 fewer allocations per
request) and does not forward `traceparent`; gRPC builds keep their own OpenTelemetry interceptors.

| | |
|---|---|
| Environment | `OTEL_EXPORTER_OTLP_ENDPOINT` (or `_TRACES_ENDPOINT`), `OTEL_EXPORTER_OTLP_HEADERS`, `OTEL_EXPORTER_OTLP_INSECURE`, `OTEL_SERVICE_NAME`, `OTEL_TRACES_SAMPLER_ARG` |
| Options | `Required()`, `WithHTTPClient(c)` |

### `drivers/mongo`

| | |
|---|---|
| Environment | `MONGO_URI`, `MONGO_DATABASE` (default: service name with `-` replaced by `_`); `MONGO_ALLOW_PLAINTEXT` |
| TLS | `tls=true` in the URI, or `mongodb+srv://`. Required outside dev unless `MONGO_ALLOW_PLAINTEXT=true` |
| Options | `Required()`, `Database(name)` |
| Access | `Database()`, `Client()`; helpers `Connect`, `All` (every document of a cursor as a slice, with about a quarter of the memory `cursor.All` allocates for small documents), `IsDuplicateKey`, `IsNotFound` |

## Writing a driver

A driver is a Go module under `drivers/<name>` that depends on the kit and on one client library.

**1. Implement `service.Driver`.**

```go
type Driver struct {
    required bool
    url      string
    conn     *client.Conn
}

func (d *Driver) Name() string { return "nats" }

func (d *Driver) Configure(env *config.Env, cfg service.Config) {
    d.url = env.String("NATS_URL", "")
    if d.required && !cfg.Dev && d.url == "" {
        env.Check(errors.New("config: NATS_URL is required outside dev"))
    }
}

func (d *Driver) Open(ctx context.Context, s *service.Service) error {
    if d.url == "" {
        return nil // optional and not configured: stay idle
    }
    conn, err := client.Connect(ctx, d.url)
    if err != nil {
        return err // never include credentials: redact URIs
    }
    d.conn = conn
    s.Health.Add(d.Name(), conn.Ping)
    s.OnShutdown(func(context.Context) error { return conn.Close() })
    return s.Provide(d.Name(), service.Capabilities{Bus: NewBus(conn)})
}
```

**2. Implement the capability interfaces it offers.** A bus implemented outside the `bus` package uses
its small driver API: `bus.PublishSettings` and `bus.SubscribeSettings` decode the options (with
defaults), `bus.InjectTrace` and `bus.ExtractTrace` carry the trace through message headers when a tracing driver is installed (they do nothing otherwise, and `InjectTrace` may return nil), and
`bus.ValidateName` applies the topic and group naming rule every backend shares.

**3. Run the conformance suites** from the driver's tests. They pin the semantics the kit and services
rely on; a driver is done when they pass.

```go
func TestBusConformance(t *testing.T) {
    bustest.Run(t, func(t *testing.T) (bus.Bus, bus.Bus) {
        srv := startTestServer(t)            // one fresh broker per subtest
        return NewBus(dial(t, srv)), NewBus(dial(t, srv)) // two "instances"
    })
}

func TestKVConformance(t *testing.T) {
    kvtest.Run(t, func(t *testing.T) kvtest.Harness {
        srv := startTestServer(t)
        return kvtest.Harness{Store: NewKV(dial(t, srv)), Advance: srv.FastForward}
    })
}
```

`Advance` moves the store's clock (a fake clock, a server-side fast-forward, or `time.Sleep` against
a real server); expiry and lockouts are part of the contract.

**4. Wire it into the repository**: add the module to `go.work`, use `replace ../../kit` in its
`go.mod` like the other drivers, document its environment at the top of `driver.go`, and add a row to
the tables above. `make release` tags it with the kit (`drivers/<name>/vX.Y.Z`).
