# Capabilities and drivers

weft separates **what** a service needs from infrastructure from **which** infrastructure provides
it. The kit defines the what as small interfaces, the *capabilities*. Drivers provide the which.

## Capabilities

| Capability | Interface | Guarantee | Used by |
|---|---|---|---|
| Durable events | `bus.Bus` | At least once per consumer group; instances of a group share work; retries, then a dead-letter stream | `s.Publish`, `s.Subscribe`, your consumers |
| Values with a lifetime | `kv.Store` | Get / Set / Delete with TTL; `Take` is atomic (exactly one concurrent caller wins); `Replace` keeps the lifetime | `jwt` revocation, the auth service's codes and refresh tokens |
| Broadcast | `pubsub.PubSub` | Every instance, at most once, nothing stored; order kept per publisher and channel | `ws` fan-out, account events from `jwt` |
| Rate-limit store | `ratelimit.Store` | Atomic count-and-lock per key across instances | `ratelimit` limiters, the gateway, auth |

`bus` and `pubsub` are deliberately different: use `bus` for anything that must not be lost (an
order was paid), `pubsub` for notices that only matter to whoever is listening now (a message for a
connected socket, "close this user's connections").

A service that delivers a message locally and then publishes it for the other instances subscribes
with `pubsub.SubscribeSkipOwn(ctx, s.PubSub, h, channels...)`: messages published through the same
`PubSub` value are left out, nothing is added to the payload, so older instances and other
languages on the same channels keep working. It is an optional method (`pubsub.OwnSkipper`);
`pubsub.NewMemory` and the Redis driver implement it, and `pubsubtest` checks it when present.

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

At shutdown, readiness fails first, listeners drain, the bus stops, then drivers close in reverse
order.

Capabilities land on the service: `s.Bus`, `s.KV`, `s.PubSub`, `s.Limits`. `s.ProvidedBy("bus")` names
the driver behind one. Two drivers offering the same capability is a start-up error, never a silent
override.

### When no driver provides a capability

| | Dev (`APP_ENV=local\|test`) | Production |
|---|---|---|
| `s.Bus` | in-memory, with a warning | in-memory, with a warning |
| `s.KV`, `s.PubSub`, `s.Limits` | in-memory stand-ins, with a warning | `nil` |
| `jwt.New` without a store | allowed (revocation skipped) | refuses to start |
| rate limiters without a store | n/a (stand-in) | deny every request (fail closed) |
| `ws` hub without pub/sub | local delivery | local delivery only (one instance) |

Mark a driver `Required()` when the service must not run without it: outside dev its missing settings
then stop the service at start-up.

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

Provides all four capabilities over one connection.

| | |
|---|---|
| Environment | `REDIS_URI`, or Sentinel: `REDIS_SENTINEL_ADDRS` (comma-separated), `REDIS_SENTINEL_MASTER_NAME` (default `mymaster`), `REDIS_PASSWORD`, `REDIS_SENTINEL_PASSWORD` |
| Options | `Required()`, `Provide(CapBus, CapKV, CapPubSub, CapLimits)`, `WithClient(c)` (use your client; the driver does not close it) |
| Access | `Client()` for commands the capabilities do not cover |
| Standalone | `NewBus`, `NewKV`, `NewPubSub`, `NewLimits` build a capability over any `*redis.Client` |
| Keys | bus: `bus:<topic>`, `bus:<topic>:dlq`; rate limits: `ratelimit:count:<key>`, `ratelimit:lockout:<key>`; kv: your keys |
| Needs | Redis 6.2 or later (`GETDEL`, `SET ... KEEPTTL`) |

### `drivers/otlp`

Exports the traces the kit creates (HTTP, gRPC, service calls, bus) over OTLP/HTTP with JSON encoding.
It provides no capability; it installs the OpenTelemetry TracerProvider and flushes it at shutdown.

| | |
|---|---|
| Environment | `OTEL_EXPORTER_OTLP_ENDPOINT` (or `_TRACES_ENDPOINT`), `OTEL_EXPORTER_OTLP_HEADERS`, `OTEL_EXPORTER_OTLP_INSECURE`, `OTEL_SERVICE_NAME`, `OTEL_TRACES_SAMPLER_ARG` |
| Options | `Required()`, `WithHTTPClient(c)` |

### `drivers/mongo`

| | |
|---|---|
| Environment | `MONGO_URI`, `MONGO_DATABASE` (default: service name with `-` replaced by `_`) |
| Options | `Required()`, `Database(name)` |
| Access | `Database()`, `Client()`; helpers `Connect`, `IsDuplicateKey`, `IsNotFound` |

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
defaults), `bus.InjectTrace` and `bus.ExtractTrace` carry the trace through message headers, and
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
