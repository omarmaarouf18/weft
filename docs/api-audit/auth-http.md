# API audit: auth and HTTP packages

Issue #8. How this audit was made: the exported surface of each package was listed from its source (`go/doc`: constants, variables, functions, types, struct fields, interface methods and methods, test files excluded), then reviewed package by package against the doc comments and the users in `services/`, `examples/`, `ports/`, `tools/` and `drivers/`. A symbol with no row here does not exist. **keep** means it is covered by [COMPATIBILITY.md](../COMPATIBILITY.md) section 2.1 for all of v1.x; **experimental** means the package says `Experimental:` and is outside the promise; **removed** and **added** are changes this audit made, with the CHANGELOG entry and the `.github/api-breaks.allow` line that go with them. Rows with a reason of their own are the ones that needed a decision; rows that say "as the package default" were reviewed and have no concern beyond the package's. Nothing is renamed or unexported beyond the removals: an awkward symbol that is used (the reason says where) stays, because renaming it now costs every consumer and gains nothing. Missing doc comments on exported identifiers are tracked in #14, not here. Before changing a row, list the package again with `go doc -all ./<pkg>`.

Totals: 174 keep, 3 removed (177 exported symbols).

## `kit/auth`

Default decision for this package: **keep**. Identity middleware: certificate identity for services, bearer tokens for users (ADR 0007).

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `GatewayOptions.Identity` | field | keep | as the package default |
| `GatewayOptions.RequireCertificate` | field | keep | as the package default |
| `GatewayOptions.Skip` | field | keep | as the package default |
| `ServiceOptions.Allow` | field | keep | as the package default |
| `ServiceOptions.AllowWithoutCertificate` | field | keep | as the package default |
| `ServiceOptions.Deny` | field | keep | as the package default |
| `UserOptions.AllowQueryToken` | field | keep | as the package default |
| `UserOptions.Roles` | field | keep | as the package default |
| `ClaimsFrom` | func | keep | as the package default |
| `FromGateway` | func | keep | as the package default |
| `RequireUser` | func | keep | as the package default |
| `ServiceFrom` | func | keep | as the package default |
| `ServicesOnly` | func | keep | as the package default |
| `WithClaims` | func | keep | as the package default |
| `GatewayOptions` | type | keep | as the package default |
| `ServiceOptions` | type | keep | as the package default |
| `UserOptions` | type | keep | as the package default |

## `kit/auth/jwt`

Default decision for this package: **keep**. Ed25519 token issuing and verification with key rotation (ADR 0006); claims and key formats are covered as persisted and wire formats.

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `DefaultAccessTTL` | const | keep | Changed to 15 minutes before the freeze (#91, listed under Breaking); frozen from here. |
| `MaxAccessTTL` | const | keep | as the package default |
| `MinAccessTTL` | const | keep | as the package default |
| `RefreshWindow` | const | keep | as the package default |
| `Claims.AMR` | field | keep | as the package default |
| `Claims.Client` | field | keep | as the package default |
| `Claims.Email` | field | keep | as the package default |
| `Claims.Role` | field | keep | as the package default |
| `Claims.SID` | field | keep | as the package default |
| `Claims.TenantID` | field | keep | as the package default |
| `Claims.UserID` | field | keep | as the package default |
| `EnvOptions.HTTPClient` | field | keep | as the package default |
| `EnvOptions.Header` | field | keep | as the package default |
| `EnvOptions.Logger` | field | keep | as the package default |
| `Options.AccessTTL` | field | keep | as the package default |
| `Options.Dev` | field | keep | as the package default |
| `Options.Events` | field | keep | as the package default |
| `Options.EventsChannel` | field | keep | as the package default |
| `Options.Issuer` | field | keep | as the package default |
| `Options.Keys` | field | keep | as the package default |
| `Options.Logger` | field | keep | as the package default |
| `Options.SessionTTL` | field | added | How long session and user revocations are remembered, for issuers whose refresh tokens outlive the 8-day default. |
| `Options.Store` | field | keep | as the package default |
| `PublicKey.ID` | field | keep | as the package default |
| `PublicKey.Key` | field | keep | as the package default |
| `RemoteOptions.Client` | field | keep | as the package default |
| `RemoteOptions.Header` | field | keep | as the package default |
| `RemoteOptions.MaxAge` | field | keep | as the package default |
| `RemoteOptions.MinInterval` | field | keep | as the package default |
| `RemoteOptions.URL` | field | keep | as the package default |
| `SigningKey.ID` | field | keep | as the package default |
| `SigningKey.Private` | field | keep | as the package default |
| `Subject.AMR` | field | keep | as the package default |
| `Subject.Client` | field | keep | as the package default |
| `Subject.Email` | field | keep | as the package default |
| `Subject.Role` | field | keep | as the package default |
| `Subject.SID` | field | keep | as the package default |
| `Subject.TenantID` | field | keep | as the package default |
| `Subject.UserID` | field | keep | as the package default |
| `GenerateSigningKey` | func | keep | as the package default |
| `New` | func | keep | as the package default |
| `NewPublicKeys` | func | keep | as the package default |
| `NewRemoteKeys` | func | keep | as the package default |
| `NewSecureToken` | func | keep | As `NewUUID`; used for refresh tokens. |
| `NewSigningKeys` | func | keep | as the package default |
| `NewUUID` | func | keep | A utility that does not belong in `jwt`, but the ready services, the example and the chat port use it; moving it would break them for no gain. Documented as the id generator of the kit. |
| `ParsePublicKeys` | func | keep | as the package default |
| `ParseSigningKeys` | func | keep | as the package default |
| `SigningKeysFromEnv` | func | keep | as the package default |
| `VerifierKeysFromEnv` | func | keep | as the package default |
| `Manager.AccessTTL` | method | keep | as the package default |
| `Manager.CheckRevocation` | method | keep | as the package default |
| `Manager.Issue` | method | keep | as the package default |
| `Manager.RevokeAllUserTokens` | method | keep | as the package default |
| `Manager.RevokeSession` | method | keep | as the package default |
| `Manager.RevokeToken` | method | keep | as the package default |
| `Manager.Verify` | method | keep | as the package default |
| `PublicKey.String` | method | keep | as the package default |
| `SigningKey.Public` | method | keep | as the package default |
| `SigningKey.String` | method | keep | as the package default |
| `SigningKeys.JWKS` | method | keep | as the package default |
| `SigningKeys.JWKSHandler` | method | keep | as the package default |
| `SigningKeys.Public` | method | keep | as the package default |
| `Claims` | type | keep | as the package default |
| `EnvOptions` | type | keep | as the package default |
| `Keys` | type | keep | as the package default |
| `Manager` | type | keep | as the package default |
| `Options` | type | keep | as the package default |
| `PublicKey` | type | keep | as the package default |
| `PublicKeys` | type | keep | as the package default |
| `RemoteKeys` | type | keep | as the package default |
| `RemoteOptions` | type | keep | as the package default |
| `SigningKey` | type | keep | as the package default |
| `SigningKeys` | type | keep | as the package default |
| `Subject` | type | keep | as the package default |
| `ErrCannotSign` | var | keep | as the package default |
| `ErrExpiredToken` | var | keep | as the package default |
| `ErrInvalidToken` | var | keep | as the package default |
| `ErrKeysUnavailable` | var | keep | as the package default |
| `ErrNoStore` | var | keep | as the package default |
| `ErrSessionRevoked` | var | keep | as the package default |
| `ErrStoreReset` | var | keep | Added with the generation marker (ADR 0011); callers match it with `errors.Is` to tell "the store lost its data" from a revoked token. |
| `ErrTokenRevoked` | var | keep | as the package default |
| `ErrUnknownKey` | var | keep | as the package default |

## `kit/httpx`

Default decision for this package: **keep**. HTTP middleware and response helpers every service uses; the error codes and the security-event fields are part of the contract.

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `ErrCodeConflict` | const | keep | as the package default |
| `ErrCodeInternal` | const | keep | as the package default |
| `ErrCodeInvalidJSON` | const | keep | as the package default |
| `ErrCodeInvalidToken` | const | keep | as the package default |
| `ErrCodeUnauthorized` | const | keep | as the package default |
| `ErrCodeUnavailable` | const | keep | as the package default |
| `HeaderRequestID` | const | keep | as the package default |
| `Page.Limit` | field | keep | as the package default |
| `Page.Page` | field | keep | as the package default |
| `PageResult.HasNext` | field | keep | as the package default |
| `PageResult.Items` | field | keep | as the package default |
| `PageResult.Limit` | field | keep | as the package default |
| `PageResult.Page` | field | keep | as the package default |
| `PageResult.Total` | field | keep | as the package default |
| `SafeError.Code` | field | keep | as the package default |
| `SafeError.Error` | field | keep | as the package default |
| `SafeError.RequestID` | field | keep | as the package default |
| `SecurityEvent.ActorID` | field | keep | as the package default |
| `SecurityEvent.ClientIP` | field | keep | as the package default |
| `SecurityEvent.Detail` | field | keep | as the package default |
| `SecurityEvent.EventType` | field | keep | as the package default |
| `SecurityEvent.Service` | field | keep | as the package default |
| `SecurityEvent.TenantID` | field | keep | as the package default |
| `SecurityEvent.Timestamp` | field | keep | as the package default |
| `BearerToken` | func | keep | as the package default |
| `Chain` | func | keep | as the package default |
| `GetIP` | func | keep | Used by auth and the chat port. Trusts `X-Forwarded-For` only behind the gateway; the gateway tests (#45) pin that. |
| `MaxBytes` | func | keep | as the package default |
| `NewAuditor` | func | keep | as the package default |
| `NewRateLimiter` | func | removed | As `httpx.RateLimiter`. |
| `PageFrom` | func | keep | as the package default |
| `Recover` | func | keep | as the package default |
| `RequestID` | func | keep | as the package default |
| `RequestIDFrom` | func | keep | as the package default |
| `SecurityHeaders` | func | keep | as the package default |
| `WithAuditOutput` | func | keep | as the package default |
| `WithQueueCapacity` | func | keep | as the package default |
| `WithRequestID` | func | keep | as the package default |
| `WithSink` | func | keep | as the package default |
| `WriteBytes` | func | keep | as the package default |
| `WriteJSON` | func | keep | as the package default |
| `WritePage` | func | keep | as the package default |
| `WriteSafeError` | func | keep | as the package default |
| `Sink.Ship` | imethod | keep | as the package default |
| `Auditor.Close` | method | keep | as the package default |
| `Auditor.Dropped` | method | keep | as the package default |
| `Auditor.Emit` | method | keep | as the package default |
| `Page.Offset` | method | keep | as the package default |
| `RateLimiter.CheckAndRecord` | method | removed | As `httpx.RateLimiter`. |
| `SinkFunc.Ship` | method | keep | as the package default |
| `Auditor` | type | keep | as the package default |
| `AuditorOption` | type | keep | as the package default |
| `Middleware` | type | keep | as the package default |
| `Page` | type | keep | as the package default |
| `PageResult` | type | keep | as the package default |
| `RateLimiter` | type | removed | An undocumented wrapper of `ratelimit.RateLimiter` that nothing used. Use `ratelimit.RateLimiter` directly. |
| `SafeError` | type | keep | as the package default |
| `SecurityEvent` | type | keep | as the package default |
| `Sink` | type | keep | as the package default |
| `SinkFunc` | type | keep | as the package default |

## `kit/tlsx`

Default decision for this package: **keep**. The one TLS policy (mutual TLS outside dev); the modes and the identity extraction are documented behaviour.

| Symbol | Kind | Decision | Reason |
|---|---|---|---|
| `Mutual` | const | keep | as the package default |
| `Plain` | const | keep | as the package default |
| `ServerOnly` | const | keep | as the package default |
| `Files.CA` | field | keep | as the package default |
| `Files.Cert` | field | keep | as the package default |
| `Files.Key` | field | keep | as the package default |
| `ClientConfig` | func | keep | as the package default |
| `LoadClientTLSConfig` | func | keep | as the package default |
| `LoadServerTLSConfig` | func | keep | as the package default |
| `NewClient` | func | keep | as the package default |
| `PeerName` | func | keep | as the package default |
| `ServerConfig` | func | keep | as the package default |
| `Files.Mode` | method | keep | as the package default |
| `Mode.String` | method | keep | as the package default |
| `Files` | type | keep | as the package default |
| `Mode` | type | keep | as the package default |
| `ErrIncomplete` | var | keep | as the package default |
