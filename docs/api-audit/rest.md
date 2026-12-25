# API audit: remaining packages

Issue #9. How this audit was made: the exported surface of each package was listed from its source (`go/doc`: constants, variables, functions, types, struct fields, interface methods and methods, test files excluded), then reviewed package by package against the doc comments and the users in `services/`, `examples/`, `ports/`, `tools/` and `drivers/`. A symbol with no row here does not exist. **keep** means it is covered by [COMPATIBILITY.md](../COMPATIBILITY.md) section 2.1 for all of v1.x; **experimental** means the package says `Experimental:` and is outside the promise; **removed** and **added** are changes this audit made, with the CHANGELOG entry and the `.github/api-breaks.allow` line that go with them. Rows with a reason of their own are the ones that needed a decision; rows that say "as the package default" were reviewed and have no concern beyond the package's. Nothing is renamed or unexported beyond the removals: an awkward symbol that is used (the reason says where) stays, because renaming it now costs every consumer and gains nothing. Missing doc comments on exported identifiers are tracked in #14, not here. Before changing a row, list the package again with `go doc -all ./<pkg>`.

Totals: 1 added, 24 experimental, 122 keep (147 exported symbols).

## `kit/svcclient`

Default decision for this package: **keep**. The outbound HTTP client for service-to-service calls.

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `Options.AttemptTimeout` | field | keep | as the package default |
| `Options.BaseURL` | field | keep | as the package default |
| `Options.MaxResponseBytes` | field | keep | as the package default |
| `Options.MaxRetries` | field | keep | as the package default |
| `Options.Name` | field | keep | as the package default |
| `Options.TLS` | field | keep | as the package default |
| `Options.Transport` | field | keep | as the package default |
| `StatusError.Body` | field | keep | as the package default |
| `StatusError.Method` | field | keep | as the package default |
| `StatusError.Path` | field | keep | as the package default |
| `StatusError.Service` | field | keep | as the package default |
| `StatusError.Status` | field | keep | as the package default |
| `New` | func | keep | as the package default |
| `StatusOf` | func | keep | as the package default |
| `Client.Delete` | method | keep | as the package default |
| `Client.Do` | method | keep | as the package default |
| `Client.Get` | method | keep | as the package default |
| `Client.NewRequest` | method | keep | as the package default |
| `Client.Post` | method | keep | as the package default |
| `Client.Put` | method | keep | as the package default |
| `Client.Send` | method | keep | as the package default |
| `StatusError.Error` | method | keep | as the package default |
| `Client` | type | keep | as the package default |
| `Options` | type | keep | as the package default |
| `StatusError` | type | keep | as the package default |
| `ErrResponseTooLarge` | var | added | Re-exports the error of the now-internal resilience layer so callers can still `errors.Is` it. |

## `kit/grpcx`

Default decision for this package: **keep**. gRPC server and client with certificate identity; its options embed grpc types, recorded in DEPENDENCIES.md.

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `ClientOptions.DefaultTimeout` | field | keep | as the package default |
| `ClientOptions.Extra` | field | keep | as the package default |
| `ClientOptions.MaxRetries` | field | keep | as the package default |
| `ClientOptions.TLS` | field | keep | as the package default |
| `Server.Health` | field | keep | as the package default |
| `ServerOptions.AllowServices` | field | keep | as the package default |
| `ServerOptions.DenyServices` | field | keep | as the package default |
| `ServerOptions.Extra` | field | keep | as the package default |
| `ServerOptions.Logger` | field | keep | as the package default |
| `ServerOptions.Registry` | field | keep | as the package default |
| `ServerOptions.RequireCertificate` | field | keep | as the package default |
| `ServerOptions.Service` | field | keep | as the package default |
| `ServerOptions.TLS` | field | keep | as the package default |
| `Dial` | func | keep | as the package default |
| `NewServer` | func | keep | as the package default |
| `ClientOptions` | type | keep | as the package default |
| `Server` | type | keep | as the package default |
| `ServerOptions` | type | keep | as the package default |

## `kit/ws`

Default decision for this package: **keep**. The WebSocket hub; the `account:events` consumer is part of the events contract (docs/events.md).

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `Conn.ID` | field | keep | as the package default |
| `Identity.SID` | field | keep | as the package default |
| `Identity.TenantID` | field | keep | as the package default |
| `Identity.UserID` | field | keep | as the package default |
| `Options.AccountEvents` | field | keep | as the package default |
| `Options.AllowedOrigins` | field | keep | as the package default |
| `Options.ChannelPrefix` | field | keep | as the package default |
| `Options.Logger` | field | keep | as the package default |
| `Options.MaxConnsPerUser` | field | keep | as the package default |
| `Options.MaxMessageBytes` | field | keep | as the package default |
| `Options.PongWait` | field | keep | as the package default |
| `Options.PubSub` | field | keep | as the package default |
| `Options.SendBuffer` | field | keep | as the package default |
| `Options.Subprotocols` | field | keep | as the package default |
| `Options.WriteWait` | field | keep | as the package default |
| `NewHub` | func | keep | as the package default |
| `NewHubContext` | func | keep | as the package default |
| `UserRoom` | func | keep | as the package default |
| `Conn.Close` | method | keep | as the package default |
| `Conn.Join` | method | keep | as the package default |
| `Conn.Leave` | method | keep | as the package default |
| `Conn.Send` | method | keep | as the package default |
| `Hub.Broadcast` | method | keep | as the package default |
| `Hub.Close` | method | keep | as the package default |
| `Hub.Count` | method | keep | as the package default |
| `Hub.DisconnectUser` | method | keep | as the package default |
| `Hub.SendToUser` | method | keep | as the package default |
| `Hub.Serve` | method | keep | as the package default |
| `Hub.Shutdown` | method | keep | Added: `Close` that also waits for the message handlers still running, for `Service.OnShutdown`. |
| `Conn` | type | keep | as the package default |
| `Handler` | type | keep | as the package default |
| `Hub` | type | keep | as the package default |
| `Identity` | type | keep | as the package default |
| `Options` | type | keep | as the package default |

## `kit/obs`

Default decision for this package: **keep**. Metrics, health and tracing setup; metric names are frozen separately (#22).

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `NewHTTPMetrics` | func | keep | as the package default |
| `NewHealth` | func | keep | as the package default |
| `NewRegistry` | func | keep | as the package default |
| `Setup` | func | keep | as the package default |
| `Transport` | func | keep | as the package default |
| `CounterVec.Add` | method | keep | as the package default |
| `CounterVec.Inc` | method | keep | as the package default |
| `CounterVec.Value` | method | keep | as the package default |
| `GaugeVec.Add` | method | keep | as the package default |
| `GaugeVec.Set` | method | keep | as the package default |
| `HTTPMetrics.Middleware` | method | keep | as the package default |
| `HTTPMetrics.Requests` | method | keep | as the package default |
| `Health.Add` | method | keep | as the package default |
| `Health.Drain` | method | keep | as the package default |
| `Health.Live` | method | keep | as the package default |
| `Health.Ready` | method | keep | as the package default |
| `Health.Run` | method | keep | as the package default |
| `HistogramVec.Count` | method | keep | as the package default |
| `HistogramVec.Observe` | method | keep | as the package default |
| `Registry.Handler` | method | keep | as the package default |
| `Registry.NewCounter` | method | keep | as the package default |
| `Registry.NewGauge` | method | keep | as the package default |
| `Registry.NewHistogram` | method | keep | as the package default |
| `Registry.Render` | method | keep | as the package default |
| `Check` | type | keep | as the package default |
| `CounterVec` | type | keep | as the package default |
| `GaugeVec` | type | keep | as the package default |
| `HTTPMetrics` | type | keep | as the package default |
| `Health` | type | keep | as the package default |
| `HistogramVec` | type | keep | as the package default |
| `Registry` | type | keep | as the package default |
| `Default` | var | keep | The process-wide registry used by `service.New` when no `WithRegistry` is given. A package-level variable, kept because every service shares one `/metrics`; tests use `service.WithRegistry`. |
| `DefaultBuckets` | var | keep | Documented default latency buckets; changing them would change metric output, so it is frozen with the metrics (#22). |

## `kit/logx`

Default decision for this package: **keep**. Structured logger construction; log fields are frozen separately (#22).

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `Options.Dev` | field | keep | as the package default |
| `Options.Level` | field | keep | as the package default |
| `Options.Output` | field | keep | as the package default |
| `Options.Service` | field | keep | as the package default |
| `New` | func | keep | as the package default |
| `Options` | type | keep | as the package default |

## `kit/storage`

Default decision for this package: **experimental**. Marked `Experimental:` (outside the v1 promise); the bytes it writes stay covered as a file format.

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `NewLocalStorage` | func | experimental | as the package default |
| `Storage.Delete` | imethod | experimental | as the package default |
| `Storage.OpenFile` | imethod | experimental | as the package default |
| `Storage.Size` | imethod | experimental | as the package default |
| `Storage.Upload` | imethod | experimental | as the package default |
| `LocalStorage.Close` | method | experimental | as the package default |
| `LocalStorage.Delete` | method | experimental | as the package default |
| `LocalStorage.OpenFile` | method | experimental | as the package default |
| `LocalStorage.Reencrypt` | method | experimental | as the package default |
| `LocalStorage.Size` | method | experimental | as the package default |
| `LocalStorage.Upload` | method | experimental | as the package default |
| `LocalStorage` | type | experimental | as the package default |
| `Storage` | type | experimental | as the package default |
| `ErrKeyExists` | var | experimental | as the package default |
| `ErrLinkUnsupported` | var | experimental | as the package default |
| `ErrNotFound` | var | experimental | as the package default |

## `kit/redact`

Default decision for this package: **experimental**. Marked `Experimental:` (outside the v1 promise).

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `PreviewToken` | func | experimental | as the package default |
| `RedactURI` | func | experimental | as the package default |

## `kit/passwordpolicy`

Default decision for this package: **experimental**. Marked `Experimental:` (outside the v1 promise).

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `MaxLength` | const | experimental | as the package default |
| `MinLength` | const | experimental | as the package default |
| `Validate` | func | experimental | as the package default |
| `ErrTooCommon` | var | experimental | as the package default |
| `ErrTooLong` | var | experimental | as the package default |
| `ErrTooShort` | var | experimental | as the package default |

## `kit/testutil`

Default decision for this package: **keep**. Test helpers for service authors; a test helper change is never a runtime break, but removing one breaks consumers' tests.

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `Tokens.PublicKeys` | field | keep | as the package default |
| `ID` | func | keep | as the package default |
| `IP` | func | keep | as the package default |
| `NewTokens` | func | keep | as the package default |
| `Suffix` | func | keep | as the package default |
| `Tokens.Token` | method | keep | as the package default |
| `Tokens` | type | keep | as the package default |

## Packages that left the public API

| Package | Decision | Reason |
|---|---|---|
| `kit/resilience` | moved to `kit/internal/resilience` (2026-12-13), then back to a public **experimental** `kit/resilience` (2026-12-16) | Only `svcclient` used it, so it left the API; a reverse proxy (the API gateway port) needs the same retries and breaker as an `http.RoundTripper`, and `internal/` made the code unreachable for it. The public package fixes what the first move was for: no `gobreaker` types and no package-level registry (each `Client` / `RoundTripper` owns its breaker and reports it with `Stats()`), no stuttering names (`Client`, `RoundTripper`), and a `RoundTripper` that returns no response together with an error. `WithUpstream5xxPassthrough` hands a proxy's client the peer's own 5xx. `svcclient` re-exports `ErrResponseTooLarge`. |
| `kit/textguard` | removed (#91) | An application-specific word list; removed, not moved. Recoverable from the git history before `be68bf6`. |
| `kit/secrets` | moved to `kit/internal/secrets` (#91) | Reached through `config.Env.Secret` and `config.Env.OptionalSecret`. |
