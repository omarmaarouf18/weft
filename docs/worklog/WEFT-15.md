# WEFT-15: Add runnable Example tests for main kit packages

## Changed
- `kit/service/example_test.go`: Added compile-only `ExampleMain` and runnable `ExampleNew` (dev mode with `service.WithGetenv`, `service.WithRegistry`, and `s.Handler()` called via `httptest`, shutting down via `s.Shutdown`).
- `kit/bus/example_test.go`: Added runnable `Example` (`bus.NewMemory`, `bus.SubscribeJSON`, `bus.PublishJSON` synchronized with a channel and closed via `b.Close`) and `ExamplePermanent` (dead-lettering with `bus.Permanent`, closing before reading `DeadLetters`).
- `kit/kv/example_test.go`: Added runnable `Example` (`kv.NewMemory`, `Set`, `Get`, atomic `Take`) and `ExampleSetNX` (`kv.SetNX` idempotency claim).
- `kit/auth/jwt/example_test.go`: Added runnable `Example` showing asymmetric Ed25519 signing/verification (`jwt.GenerateSigningKey`, `jwt.NewSigningKeys`, `jwt.NewPublicKeys`, `jwt.New` in dev mode with shared `kv.NewMemory`) and token revocation (`RevokeToken` -> `ErrTokenRevoked`).
- `kit/auth/example_test.go`: Added runnable `ExampleRequireUser` (anonymous 401 vs. valid bearer token 200 with `auth.ClaimsFrom`) and `ExampleRequireUser_roles` (403 for non-matching role vs. 200 for allowed role).
- `kit/httpx/example_test.go`: Added runnable `ExampleChain` (`httpx.Chain`, `httpx.RequestID`, `httpx.SecurityHeaders`, `httpx.Recover`, `httpx.WriteJSON`) and `ExampleWriteSafeError` (sanitized error body with `httpx.SafeError` and preserved request ID).

## Decisions
- Used `jwt.GenerateSigningKey` + `jwt.NewSigningKeys` + `jwt.New` instead of `kit/testutil.NewTokens` in `kit/auth/example_test.go` and `kit/auth/jwt/example_test.go`: Go `Example` functions take no `*testing.T`, and `testutil.NewTokens(t testing.TB)` requires a `testing.TB` (which cannot be implemented outside package `testing` due to its unexported `private()` method). Using the public `jwt` constructors directly is also what pkg.go.dev readers copy into application code.
- Set `"LOG_LEVEL": "error"` in `kit/service/example_test.go`'s `ExampleNew`: `service.New` initializes `logx.New` targeting `os.Stdout` and emits dev-mode `WARN` lines when no drivers are attached; setting `LOG_LEVEL=error` keeps `os.Stdout` deterministic for the `// Output:` check without changing any non-test code.
- Used `httptest.NewRecorder()` and `Handler.ServeHTTP` rather than `httptest.NewServer` + `http.DefaultClient` to avoid idle keep-alive connection goroutines that could interfere with `goleak` checks in packages that run `goleak.VerifyTestMain`.
- In `kit/bus/example_test.go`'s `ExamplePermanent`, closed the bus after the handler signalled completion and before calling `b.DeadLetters` so the dead-letter append completes with a strict happens-before edge and zero sleeps.

## Questions for the owner
- None (work stopped here? no).
- For CHANGELOG: Added runnable `Example` tests for `kit/service`, `kit/bus`, `kit/kv`, `kit/auth/jwt`, `kit/auth`, and `kit/httpx` so pkg.go.dev renders verified usage examples (#15).

## Verification (literal output)
`go test -race -count=3 -run Example -v` on the six packages passes. Gate: `make check` passes (it is
what lets this be committed).

## Not verified
- How pkg.go.dev renders the examples (needs a published version).
