# WEFT-133: ratelimit Decide and an httpx 429/503 middleware

## Changed
- `kit/ratelimit/decide.go`: `RateLimiter.Decide(key) Decision` answers `Allow`, `Limited` (with `Wait`)
  or `Unavailable` (no store or store error, with `Err`). Additive; `CheckAndRecord*` are unchanged.
- `kit/httpx/ratelimit_middleware.go`: `RateLimit(l, key)` middleware and `WriteDecision(w, r, d)` for
  handlers that limit by their own key. 429 `{"error":"too many requests","code":"rate_limited"}` or 503
  through `WriteSafeError`, both with `Retry-After` in whole seconds rounded up. New `ErrCodeRateLimited`.

## Decisions
- A failing store is `Unavailable` (503) in `Decide`, not `Limited` as in `CheckAndRecordDetailed`: the
  client did nothing wrong. Both still deny (fail closed).
- `Decide` does not log; `WriteDecision` logs the cause with the request id via `WriteSafeError`.
- A nil limiter passed to `RateLimit` turns limiting off; a limiter without a store fails closed (503).
- New files only, so the parallel #145 (kit/ratelimit) and #134 (kit/httpx) work does not conflict.
- `services/gateway` and the ports are not migrated here (ports are in PR #129).

## Verification (literal output)
gate stamp written for tree 831c626ece70
GATE PASSED

## Not verified
- govulncheck: vulnerability database unreachable from this sandbox; CI checks it.
- actionlint: not installed here; CI runs it.
