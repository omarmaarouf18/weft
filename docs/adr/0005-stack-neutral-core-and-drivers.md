# 0005: A stack-neutral core with pluggable drivers

- Status: accepted
- Date: 2026-12-03

## Context
The kit imported Redis and MongoDB directly: `service` opened both connections, `jwt` revocation,
`ratelimit` and `ws` fan-out took a `*redis.Client`, and the event bus defaulted to Redis Streams.
A service that wanted PostgreSQL, NATS or Kafka had to fight the kit, and every service compiled
both clients whether it used them or not.

## Decision
1. **The core declares capabilities as interfaces and ships an in-memory implementation of each**:
   `bus.Bus` (durable events), `kv.Store` (values with a lifetime), `pubsub.PubSub` (broadcast to
   every instance), `ratelimit.Store` (counters with lockouts). Packages that need state take the
   interface (`jwt` takes `kv.Store` and `pubsub.Publisher`, `ws` takes `pubsub.PubSub`). The `kit`
   module depends on no database, cache or broker client.
2. **Drivers are separate Go modules** under `drivers/<name>` (`drivers/redis`, `drivers/mongo`).
   A driver implements one or more capabilities and may expose its native client. Adding PostgreSQL,
   NATS or Kafka is a new module; the core does not change.
3. **A service receives drivers as options**: `service.Main("orders", setup, service.With(redis.New(),
   mongo.New()))`. A driver reads its own settings during configuration (so every configuration
   error is still reported at once), connects during start-up, registers its readiness check and its
   shutdown, and fills the capability slots it provides (`s.Bus`, `s.KV`, `s.PubSub`, `s.Limits`).
   Two drivers providing the same capability is a start-up error, not a silent override.
4. **Every capability has an exported conformance suite** (`bustest`, `kvtest`, `pubsubtest`,
   `ratelimittest`). The memory implementation and every driver run the same suite, so a new driver
   is correct when the suite passes.
5. **Missing capabilities**: outside dev a service without a bus driver does not start (the
   in-process bus would lose events silently); `service.WithoutBus()` opts out a service that neither
   publishes nor subscribes. In dev (`APP_ENV=local|test`) a missing bus, `kv`, `pubsub` or `ratelimit` store gets its in-process
   implementation, so a service runs and tests with no infrastructure. Outside dev it stays nil and
   its users fail closed or stay local: `jwt` refuses to start without a `kv.Store`, rate limiters
   deny every request without a store, `ws` without pub/sub delivers on the local instance only.

## Consequences
- Breaking kit API (pre-1.0, minor bump): `service.RequireMongo/RequireRedis`, `Service.Mongo`,
  `Service.MongoClient`, `Service.Redis`, `Config.MongoURI/MongoDatabase/RedisURI`, `jwt.Options.Redis`,
  `ws.Options.Redis`, the `ratelimit` constructors and `kit/mongox`, `kit/redisx`, `bus.NewRedis` move
  or change. Requiring a dependency is now `redis.New(redis.Required())`.
- Each driver module is versioned and tagged on its own (`drivers/redis/vX.Y.Z`).
- Driver authors need a few exported helpers from the core (option decoding and trace propagation in
  `bus`), kept small and documented as driver API.
- Tests no longer need a Redis double for code that only needs a capability: the memory
  implementation is enough.
