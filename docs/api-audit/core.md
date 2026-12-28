# API audit: core packages

Issue #7. How this audit was made: the exported surface of each package was listed from its source (`go/doc`: constants, variables, functions, types, struct fields, interface methods and methods, test files excluded), then reviewed package by package against the doc comments and the users in `services/`, `examples/`, `ports/`, `tools/` and `drivers/`. A symbol with no row here does not exist. **keep** means it is covered by [COMPATIBILITY.md](../COMPATIBILITY.md) section 2.1 for all of v1.x; **experimental** means the package says `Experimental:` and is outside the promise; **removed** and **added** are changes this audit made, with the CHANGELOG entry and the `.github/api-breaks.allow` line that go with them. Rows with a reason of their own are the ones that needed a decision; rows that say "as the package default" were reviewed and have no concern beyond the package's. Nothing is renamed or unexported beyond the removals: an awkward symbol that is used (the reason says where) stays, because renaming it now costs every consumer and gains nothing. Missing doc comments on exported identifiers are tracked in #14, not here. Before changing a row, list the package again with `go doc -all ./<pkg>`.

Totals: 227 keep, 5 removed (232 exported symbols).

## `kit/service`

Default decision for this package: **keep**. The entry point every service is built on; frozen as documented in COMPATIBILITY.md section 2.1.

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `Capabilities.Bus` | field | keep | A new capability is a new field; adding a field to a struct is not a break. |
| `Capabilities.KV` | field | keep | As `Capabilities.Bus`. |
| `Capabilities.Limits` | field | keep | As `Capabilities.Bus`. |
| `Capabilities.PubSub` | field | keep | As `Capabilities.Bus`. |
| `Config.AdminAddr` | field | keep | as the package default |
| `Config.AppEnv` | field | keep | as the package default |
| `Config.Dev` | field | keep | as the package default |
| `Config.DrainDelay` | field | keep | as the package default |
| `Config.GRPCAddr` | field | keep | as the package default |
| `Config.GatewayIdentity` | field | keep | as the package default |
| `Config.HTTPAddr` | field | keep | as the package default |
| `Config.LogLevel` | field | keep | as the package default |
| `Config.Name` | field | keep | as the package default |
| `Config.ReadTimeout` | field | keep | as the package default |
| `Config.ShutdownTimeout` | field | keep | as the package default |
| `Config.TLS` | field | keep | as the package default |
| `Service.Audit` | field | keep | as the package default |
| `Service.Bus` | field | keep | Exported field kept by ADR 0009: capabilities are plain fields so a driver and a test can read them; the wrapper is reached with `bus.Unwrap`. |
| `Service.ClientTLS` | field | keep | as the package default |
| `Service.Config` | field | keep | as the package default |
| `Service.Env` | field | keep | as the package default |
| `Service.Health` | field | keep | as the package default |
| `Service.KV` | field | keep | Exported capability field (ADR 0009). |
| `Service.Limits` | field | keep | Exported capability field (ADR 0009). |
| `Service.Log` | field | keep | as the package default |
| `Service.Metrics` | field | keep | as the package default |
| `Service.Name` | field | keep | as the package default |
| `Service.PubSub` | field | keep | Exported capability field (ADR 0009). |
| `Service.ServerTLS` | field | keep | as the package default |
| `BehindGateway` | func | keep | as the package default |
| `EnvName` | func | keep | as the package default |
| `LoadConfig` | func | keep | as the package default |
| `Main` | func | keep | as the package default |
| `New` | func | keep | as the package default |
| `PublicListener` | func | keep | as the package default |
| `With` | func | keep | as the package default |
| `WithGetenv` | func | keep | The test seam for configuration; used by every service test. |
| `WithLargeBodies` | func | keep | as the package default |
| `WithRegistry` | func | keep | The test seam for metrics; used by every service test. |
| `WithoutBus` | func | keep | Added before the freeze (#91): a service that neither publishes nor subscribes says so, instead of falling back to an in-process bus in production. |
| `Driver.Configure` | imethod | keep | `Driver` is implemented outside the repository and never gets a method (COMPATIBILITY.md 2.1); growth is by optional interfaces such as `Provider`. |
| `Driver.Name` | imethod | keep | As `Driver.Configure`. |
| `Driver.Open` | imethod | keep | As `Driver.Configure`. |
| `Provider.Provides` | imethod | keep | Optional interface (ADR 0009 pattern) that a driver may implement; the redis, mongo and otlp drivers do. |
| `Service.Addr` | method | keep | as the package default |
| `Service.AdminAddr` | method | keep | as the package default |
| `Service.AdminHandler` | method | keep | as the package default |
| `Service.Client` | method | keep | as the package default |
| `Service.Context` | method | keep | as the package default |
| `Service.Dial` | method | keep | as the package default |
| `Service.GRPC` | method | keep | as the package default |
| `Service.GRPCAddr` | method | keep | as the package default |
| `Service.HTTPClient` | method | keep | as the package default |
| `Service.Handle` | method | keep | as the package default |
| `Service.HandleFunc` | method | keep | as the package default |
| `Service.Handler` | method | keep | as the package default |
| `Service.OnDrain` | method | keep | Added for services with open streaming responses (SSE), which `http.Server.Shutdown` waits for but does not end. |
| `Service.OnShutdown` | method | keep | as the package default |
| `Service.Provide` | method | keep | as the package default |
| `Service.ProvidedBy` | method | keep | as the package default |
| `Service.Publish` | method | keep | as the package default |
| `Service.Run` | method | keep | as the package default |
| `Service.ServicesOnly` | method | keep | as the package default |
| `Service.Shutdown` | method | keep | as the package default |
| `Service.Start` | method | keep | as the package default |
| `Service.Subscribe` | method | keep | as the package default |
| `Service.TokenVerifier` | method | keep | as the package default |
| `Service.Use` | method | keep | as the package default |
| `Capabilities` | type | keep | as the package default |
| `Config` | type | keep | as the package default |
| `Driver` | type | keep | as the package default |
| `Option` | type | keep | as the package default |
| `Provider` | type | keep | as the package default |
| `Service` | type | keep | as the package default |
| `ErrNoBus` | var | keep | The error every call returns on a bus-less service; callers match it with `errors.Is`. |

## `kit/config`

Default decision for this package: **keep**. The typed, error-collecting environment reader; its documented behaviour is part of the env-var contract.

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `FromMap` | func | keep | as the package default |
| `FromOS` | func | keep | as the package default |
| `New` | func | keep | as the package default |
| `Env.AppEnv` | method | keep | as the package default |
| `Env.Bool` | method | keep | as the package default |
| `Env.Check` | method | keep | as the package default |
| `Env.Dev` | method | keep | as the package default |
| `Env.Duration` | method | keep | as the package default |
| `Env.Err` | method | keep | as the package default |
| `Env.Int` | method | keep | as the package default |
| `Env.List` | method | keep | as the package default |
| `Env.OptionalSecret` | method | keep | as the package default |
| `Env.Required` | method | keep | as the package default |
| `Env.RequiredInProd` | method | keep | as the package default |
| `Env.Secret` | method | keep | as the package default |
| `Env.String` | method | keep | as the package default |
| `Env` | type | keep | as the package default |

## `kit/bus`

Default decision for this package: **keep**. The bus capability; the interface is frozen by ADR 0009 and grows only through optional interfaces.

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `DeadLetter.Group` | field | keep | as the package default |
| `DeadLetter.Reason` | field | keep | as the package default |
| `Message.Attempt` | field | keep | as the package default |
| `Message.Data` | field | keep | as the package default |
| `Message.Headers` | field | keep | as the package default |
| `Message.ID` | field | keep | as the package default |
| `Message.Key` | field | keep | as the package default |
| `Message.PublishedAt` | field | keep | as the package default |
| `Message.Topic` | field | keep | as the package default |
| `PublishConfig.Headers` | field | keep | Part of the driver API: the decoded form of the publish options. |
| `PublishConfig.Key` | field | keep | Part of the driver API. |
| `SubscribeConfig.Block` | field | keep | as the package default |
| `SubscribeConfig.ClaimIdle` | field | keep | as the package default |
| `SubscribeConfig.Concurrency` | field | keep | as the package default |
| `SubscribeConfig.FromStart` | field | keep | as the package default |
| `SubscribeConfig.HandlerTimeout` | field | keep | as the package default |
| `SubscribeConfig.MaxDeliveries` | field | keep | as the package default |
| `ClaimIdle` | func | keep | as the package default |
| `Concurrency` | func | keep | as the package default |
| `Drain` | func | keep | Shuts down through `Drainer`, else `Close`. |
| `Drainer.Drain` | imethod | keep | as `Drainer` |
| `Drainer` | type | keep | Optional interface (ADR 0009): `Close` with a bound. |
| `DefaultSubscribeConfig` | func | keep | as the package default |
| `ExtractTrace` | func | keep | Driver API (#11): the consumer side of trace propagation. |
| `FromStart` | func | keep | as the package default |
| `HandlerTimeout` | func | keep | as the package default |
| `InjectTrace` | func | keep | Driver API (#11): the producer side of trace propagation through message headers. |
| `Instrument` | func | keep | Used by `service` to count `bus_*` metrics; exported so a service built without `service.New` (tests, tools) gets the same counters. Not for drivers: they stay uninstrumented. |
| `IsPermanent` | func | keep | as the package default |
| `MaxDeliveries` | func | keep | as the package default |
| `NewMemory` | func | keep | as the package default |
| `Permanent` | func | keep | as the package default |
| `PublishJSON` | func | keep | as the package default |
| `PublishSettings` | func | keep | Driver API (#11): how a bus implementation reads `PublishOption`s. Documented as such in `docs/drivers.md`. |
| `SubscribeJSON` | func | keep | as the package default |
| `SubscribeSettings` | func | keep | Driver API (#11). |
| `Unwrap` | func | keep | Decided in ADR 0009: `s.Bus` is wrapped to count metrics, so a driver-specific assertion needs `bus.Unwrap`. |
| `ValidateName` | func | keep | Driver API (#11): every driver enforces the same topic and group rule. |
| `WithHeader` | func | keep | as the package default |
| `WithKey` | func | keep | as the package default |
| `Bus.Close` | imethod | keep | as the package default |
| `Bus.DeadLetters` | imethod | keep | as the package default |
| `Bus.Publish` | imethod | keep | as the package default |
| `Bus.Subscribe` | imethod | keep | as the package default |
| `Memory.Close` | method | keep | as the package default |
| `Memory.DeadLetters` | method | keep | as the package default |
| `Memory.Drain` | method | keep | Implements `Drainer`. |
| `Memory.Publish` | method | keep | as the package default |
| `Memory.Subscribe` | method | keep | as the package default |
| `Bus` | type | keep | as the package default |
| `DeadLetter` | type | keep | as the package default |
| `Handler` | type | keep | as the package default |
| `Memory` | type | keep | as the package default |
| `Message` | type | keep | as the package default |
| `PublishConfig` | type | keep | as the package default |
| `PublishOption` | type | keep | as the package default |
| `SubscribeConfig` | type | keep | as the package default |
| `SubscribeOption` | type | keep | as the package default |

## `kit/bus/bustest`

Default decision for this package: **keep**. The conformance suite a third-party driver runs; frozen with the interface it tests.

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `Run` | func | keep | as the package default |
| `RunDrain` | func | keep | The opt-in suite for `bus.Drainer`. |

## `kit/kv`

Default decision for this package: **keep**. The kv capability; frozen by ADR 0009, `BatchGetter` is the pattern for growth.

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `MemoryOptions.Now` | field | keep | as the package default |
| `Value.Data` | field | keep | as the package default |
| `Value.Found` | field | keep | as the package default |
| `GetMany` | func | keep | as the package default |
| `NewMemory` | func | keep | as the package default |
| `BatchGetter.GetMany` | imethod | keep | as the package default |
| `Store.Delete` | imethod | keep | as the package default |
| `Store.Get` | imethod | keep | as the package default |
| `Store.Replace` | imethod | keep | as the package default |
| `Store.Set` | imethod | keep | as the package default |
| `Store.Take` | imethod | keep | as the package default |
| `Memory.Delete` | method | keep | as the package default |
| `Memory.Get` | method | keep | as the package default |
| `Memory.GetMany` | method | keep | as the package default |
| `Memory.Replace` | method | keep | as the package default |
| `Memory.Set` | method | keep | as the package default |
| `Memory.Take` | method | keep | as the package default |
| `BatchGetter` | type | keep | as the package default |
| `Memory` | type | keep | as the package default |
| `MemoryOptions` | type | keep | as the package default |
| `Store` | type | keep | as the package default |
| `Value` | type | keep | as the package default |
| `ErrEmptyKey` | var | keep | as the package default |

## `kit/kv/kvtest`

Default decision for this package: **keep**. The conformance suite for kv drivers; `RunGetMany` is the opt-in suite of the optional interface.

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `Harness.Advance` | field | keep | as the package default |
| `Harness.Store` | field | keep | as the package default |
| `Run` | func | keep | as the package default |
| `RunGetMany` | func | keep | as the package default |
| `Harness` | type | keep | as the package default |

## `kit/pubsub`

Default decision for this package: **keep**. The pub/sub capability; frozen by ADR 0009.

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `MemoryOptions.QueueSize` | field | keep | as the package default |
| `Match` | func | keep | as the package default |
| `NewMemory` | func | keep | as the package default |
| `PubSub.Subscribe` | imethod | keep | as the package default |
| `Publisher.Publish` | imethod | keep | as the package default |
| `Subscription.Close` | imethod | keep | as the package default |
| `Memory.Publish` | method | keep | as the package default |
| `Memory.Subscribe` | method | keep | as the package default |
| `Handler` | type | keep | as the package default |
| `Memory` | type | keep | as the package default |
| `MemoryOptions` | type | keep | as the package default |
| `PubSub` | type | keep | as the package default |
| `Publisher` | type | keep | as the package default |
| `Subscription` | type | keep | as the package default |
| `ErrNoChannels` | var | keep | as the package default |

## `kit/pubsub/pubsubtest`

Default decision for this package: **keep**. The conformance suite for pub/sub drivers.

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `Run` | func | keep | as the package default |

## `kit/ratelimit`

Default decision for this package: **keep**. The rate-limit capability and its two limiters; the `Store` interface is frozen by ADR 0009.

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `MemoryStoreOptions.Now` | field | keep | as the package default |
| `Policy.FixedWindow` | field | added | Added before `v1.0.0-rc.1`: `RateLimiter` counts per window, failures keep counting until a pause. |
| `Policy.KeepCount` | field | keep | as the package default |
| `Policy.Limit` | field | keep | as the package default |
| `Policy.Lockout` | field | keep | as the package default |
| `Policy.MaxLockout` | field | keep | as the package default |
| `Policy.Window` | field | keep | as the package default |
| `Result.Locked` | field | keep | as the package default |
| `Result.RetryAfter` | field | keep | as the package default |
| `NewAuthRateLimiter` | func | keep | as the package default |
| `NewMemoryStore` | func | keep | as the package default |
| `NewRateLimiter` | func | keep | as the package default |
| `NewReviewerRateLimiter` | func | removed | Specific to one application (reviewer console of saas-core), unused by weft or the chat port. Removed with owner approval, like `textguard`. |
| `Store.Allow` | imethod | keep | as the package default |
| `Store.Locked` | imethod | keep | as the package default |
| `Store.Record` | imethod | keep | as the package default |
| `Store.Reset` | imethod | keep | as the package default |
| `AuthRateLimiter.IsLocked` | method | keep | as the package default |
| `AuthRateLimiter.RecordFailure` | method | keep | as the package default |
| `AuthRateLimiter.Reset` | method | keep | as the package default |
| `MemoryStore.Allow` | method | keep | as the package default |
| `MemoryStore.Locked` | method | keep | as the package default |
| `MemoryStore.Record` | method | keep | as the package default |
| `MemoryStore.Reset` | method | keep | as the package default |
| `Policy.LockoutFor` | method | keep | as the package default |
| `RateLimiter.CheckAndRecord` | method | keep | as the package default |
| `RateLimiter.CheckAndRecordDetailed` | method | keep | as the package default |
| `ReviewerRateLimiter.IsLocked` | method | removed | As `NewReviewerRateLimiter`. |
| `ReviewerRateLimiter.RecordFailure` | method | removed | As `NewReviewerRateLimiter`. |
| `ReviewerRateLimiter.Reset` | method | removed | As `NewReviewerRateLimiter`. |
| `AuthRateLimiter` | type | keep | as the package default |
| `MemoryStore` | type | keep | as the package default |
| `MemoryStoreOptions` | type | keep | as the package default |
| `Policy` | type | keep | as the package default |
| `RateLimiter` | type | keep | as the package default |
| `Result` | type | keep | as the package default |
| `ReviewerRateLimiter` | type | removed | As `NewReviewerRateLimiter`. |
| `Store` | type | keep | as the package default |
| `ErrNoStore` | var | keep | as the package default |

## `kit/ratelimit/ratelimittest`

Default decision for this package: **keep**. The conformance suite for rate-limit stores.

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `Harness.Advance` | field | keep | as the package default |
| `Harness.Store` | field | keep | as the package default |
| `Run` | func | keep | as the package default |
| `Harness` | type | keep | as the package default |
