# Port report: saas-core user-service on weft

The fifth service rebuilt on weft, after [`saas-chat`](saas-chat.md), [`saas-notification`](saas-notification.md),
[`saas-gateway`](saas-gateway.md) and [`saas-auth`](saas-auth.md), as a normal port on the kit (the ready
`services/user` is not grown, by the owner's decision).

Code: [`ports/saas-user`](../../ports/saas-user). Original: `saas-core/services/user-service`.

## Size

Counted the same way on both sides (`wc -l` over `*.go`, tests apart; generated files excluded).

| | Original | weft port | Change |
|---|---|---|---|
| Production Go lines | 16,820 | 16,913 | +1 % |
| Test lines | 33,557 | 34,053 | (the original's 103 test files are kept and adapted; 5 files added) |
| Binary, as the Dockerfile builds it (`-trimpath -ldflags="-s -w"`, `CGO_ENABLED=0`) | 15.8 MiB | 16.0 MiB (gRPC and OpenTelemetry are opt-in drivers, not linked) | +1 % |
| Packages linked | 396 | 338 | |

There is no saving, and the binary is larger. This service is almost all domain logic (the booking and
dispatch cascade, price negotiation, escrow and COD settlement, the wallet and ledger, payouts, reconciliation,
subscriptions, ratings, the reviewer console's views), and the port keeps that code as it was. What the
kit takes over is the plumbing: configuration, server and client mTLS, token verification, the Redis
limiters, security events, probes, metrics, request ids, panic recovery and shutdown. That plumbing is
small next to 16,000 lines of business rules, and the kit's own packages (telemetry, the Redis and Mongo
drivers) cost more binary than the shared package they replace ([#138](https://github.com/omarmaarouf18/weft/issues/138)).

## Contract kept

- All routes of the original, with the same paths, methods, status codes, error bodies and validation:
  `/users/services*` (list, create, update, photo upload and read), `/users/jobs/*` (track, quote, get,
  owner, mine, complete, pickup, cancel, cancellation request and response, price proposal and response,
  rate, location update), `/users/employee/*` (accept, decline, location), `/users/employees/available`,
  `/users/wallet*`, `/users/ledger`, `/users/platform/config`, `/users/subscription*`, `/users/ratings`,
  `/users/geo/*`, the reconciliation routes, `/users/admin/*` and `/admin/*` (overview, jobs, services,
  subscriptions, payouts, reconciliation, audit), `/users/internal/admin-audit`,
  `/users/internal/account/close` and `/users/internal/account/erase`, `GET /health`, `GET /`.
- Same MongoDB database layout (collections `services`, `jobs`, `wallets`, `transaction_ledger`,
  `platform_config`, `subscriptions`, `ratings`, `payout_requests`, `employee_locations`, `admin_audit`),
  same indexes (the two multi-document transactions are kept).
- Same token claims. Tokens issued by the auth port (or the original in Ed25519 mode) verify as before.
- Same stored photo format (`internal/docstorage` is the original `shared/infra/storage`, as in the auth
  port) and the same signed photo links: with `PHOTO_SIGNING_SECRET` set to the value the original had
  in `JWT_SECRET`, links already handed out stay valid.
- Same pricing, settlement, cascade and sweeper behaviour: the handler tests of the original check them
  and all pass (see below). The cascade sweeper still runs in every instance, as in the original.
- Body limits: 1 MiB, 10 MiB for service photo uploads.
- Same limiter budgets per action (20/min for booking and negotiation, 10/min for cancellation, rating,
  deposits and tickets, 60/min for the read routes), and the same minimum of 3 s between location updates
  of one job; a limiter that cannot reach its store denies (fail closed, with 503), an idempotency store that cannot
  be reached proceeds without deduplication (fail open, as the original did).

## Intentional changes

| Change | Why |
|---|---|
| Callers are identified by their mTLS certificate name, not by `X-Internal-Token` / `X-Gateway-Secret` | ADR 0010 removed the shared secrets. The internal routes (the internal view of `GET /users/jobs/get`, `/users/internal/admin-audit`, the calls other services make on a job) accept the certificates in `INTERNAL_CALLERS` (default `auth-service,chat-service,notification-service,reviewer-console`); the reviewer routes accept `REVIEWER_CALLERS` (default `reviewer-console`) plus the reviewer token, which user-service still checks with auth-service. The original accepted any holder of a certificate **and** the shared token. |
| `/users/internal/account/*` accept only the certificate of `auth-service`, whatever `INTERNAL_CALLERS` says | They close and erase accounts, and only auth-service calls them. |
| The gateway certificate never counts as an internal caller | Public traffic carries it. It is also the only certificate believed about `X-Forwarded-For` / `X-Real-IP` (`GATEWAY_IDENTITY`); the original believed them whenever the shared secret matched. |
| Tokens are verified with Ed25519 public keys only (`JWT_PUBLIC_KEYS` or `JWT_JWKS_URL`); HS256 and `JWT_SECRET` are not supported | The kit refuses `JWT_SECRET` (ADR 0010). The auth port signs Ed25519 only. |
| `PHOTO_SIGNING_SECRET` (required) signs the photo links instead of `JWT_SECRET` | `JWT_SECRET` must be unset. Copy the old value to keep existing links valid. |
| The location throttle and idempotency keys use the kit's limiter and key-value store, not a Redis Lua script and `SET NX` | The kit has no atomic set-if-absent ([#149](https://github.com/omarmaarouf18/weft/issues/149)). The behaviour is the same (one in-flight update per job, 3 s minimum, first request owns an idempotency key, duplicates get 409 or a replay for 24 h) but the Redis key names differ: an original instance and a ported one running side by side do not see each other's reservations. Move traffic in one step, not by weighted routing. |
| A limiter that cannot reach its store answers 503 with `Retry-After: 30` | The original answered 429 "too many requests", which blames the client. The request is still denied; the 429 for a real limit is unchanged. The location throttle still answers 500 when its store fails, as in the original. |
| `ALLOW_TEST_PAYMENT_BYPASS` is refused outside `APP_ENV=local\|test`; the published development `DOCUMENT_ENCRYPTION_KEY` is refused outside dev | The original refused the bypass only with `APP_ENV=production` (and the development key only in production); the port refuses both for anything but local and test, as the kit does for its own relaxations. saas-core's staging stack runs `APP_ENV=local`, so it is not affected. |
| All logging goes through `internal/logsafe` (CR/LF stripped from every argument) | Log injection (CodeQL). |
| Security events go through the kit's auditor (a JSON line per event); CloudWatch shipping is dropped | The kit has no CloudWatch client. The container's log driver does the shipping. |
| Amounts must be finite and not negative: a proposed price is checked before booking and again on accept, and every wallet operation refuses anything else (`ErrInvalidAmount`) | A negative price credited the customer's wallet when the job was booked. The store check covers prices that were saved before the fix. |
| `GET /users/employees/available` gives customers approximate positions: the same JSON shape, coordinates rounded to 0.01 degrees (about 1 km), no `employee_id` or `active_job_id`, times to the minute | The original gave every signed-in customer each courier's identity and exact live position. Owners, employees and services see what they saw before. |
| MongoDB is required | The original fell back to memory when `MONGO_URI` was unset. |
| Database name from `MONGO_DATABASE` (not `USER_MONGO_DATABASE`) | The kit's convention. The default would be `user_service`, an empty database: set `MONGO_DATABASE=user_db` (the overlay does). |
| The command-line flags `--count-unfunded-digital-jobs`, `--count-stuck-cod-reconciliation-jobs` and `--repair-stuck-cod-reconciliation-jobs [--confirm]` are not in the binary | They are one-off operations, not part of the service. The store functions behind them (`CountUnfundedDigitalJobsAt`, `CountStuckCODReconciliationJobsAt`, `RepairStuckCODReconciliationJobsAt`) are kept and tested, so a small `cmd/` can be added; until then run them from the original repository against the same database. |
| Probes and metrics are the kit's (`/healthz`, `/readyz`, `/metrics`) | `GET /health` stays for saas-core's tooling. |

## Migration notes

- **Order.** The auth port signs Ed25519 only, and this port verifies Ed25519 only: both sides must have
  moved off HS256 before either is swapped. The auth port's `GET /auth/reviewer/verify` now also accepts
  user-service's certificate (it did not before this port existed).
- **The shared token is still needed while auth, chat or notification are the original services.** The
  port calls them and they check `X-Internal-Token`; the kit refuses `INTERNAL_SERVICE_TOKEN`, so the port
  reads it as `LEGACY_INTERNAL_TOKEN` (off by default) and sends it to its peers. Remove it once those are
  ported ([#143](https://github.com/omarmaarouf18/weft/issues/143)). Going the other way, original services
  keep working against the port: they present their own certificate (checked against `INTERNAL_CALLERS`) and
  the `X-Internal-Token` they also send is ignored.
- Blank `GATEWAY_SECRET`, `INTERNAL_SERVICE_TOKEN`, `JWT_SECRET` for the port itself (the kit stops at
  startup if they are set). The overlay does.
- Certificates: `GATEWAY_IDENTITY=api-gateway`, `TLS_CERT_PATH`/`TLS_KEY_PATH`/`TLS_CA_PATH` as before.
- **Storage user:** run the container as `user: "100:101"`. The original image's `appuser` owns the
  existing volume; the weft image's default user (65532) cannot write it and every photo upload answers
  503. The overlay does this, and gives a fresh volume to the same user. A rollback needs no `chown`.
- Photos: mount the same volume. `STORAGE_BASE_DIR` is where the encrypted files are, `STORAGE_BASE_URL`
  the prefix of the signed links (default `/api/v1`, as before).
- Image: release builds publish `ghcr.io/omarmaarouf18/weft-saas-user`
  (`.github/workflows/images.yml`).
- Memory in production: the port's runtime memory has not been measured (no Docker in the session that
  wrote it); run the benchmark (`bench/saas-core`) before pinning a limit.
- `-check-env` validates the service's own variables too (`service.WithConfigCheck`): it refuses what
  start-up refuses, without connecting to anything. It needs the variables and the certificate files
  the container really gets, so run it as `docker compose run --rm --no-deps user-service -check-env`;
  saas-core's CD pre-flight passes placeholder certificate paths, which the kit refuses (it reads the files).

## Stability evidence

- `go test -race ./...` in `ports/saas-user` against a real MongoDB 8 (`TEST_MONGO_URI`): every package
  passes (handlers, store, models, geo, docstorage, logsafe and the service wiring), 700+ tests, none
  skipped. The original's 103 test files are kept, adapted to the new identity model (certificates instead
  of the shared token), to the kit's token manager, and to in-memory stores where they used miniredis.
- New tests: the service wiring (`main_test.go`: configuration refusals, `/health`, `/`, a certificate
  matrix over the real mux for the internal job view: no certificate, a stranger, the gateway, each
  internal service; spoofed `X-Internal-Token`, `X-Gateway-Secret`, `X-Gateway-Identity` and
  `X-Service-Name` headers are not an identity; a reviewer token is believed only from a reviewer relay;
  an oversized body is refused), the location throttle (first update, in flight, too soon, release,
  clear, fail closed, 20 concurrent updates yield exactly one reservation), idempotency (first caller,
  conflict, replay, release, isolation of keys, fail open, 24 h lifetime), the client-address rule (believed
  only from the gateway certificate) and the legacy-token shim (sent only when configured).
- Tests that need MongoDB skip without `TEST_MONGO_URI`; CI's Gate job has `mongo:7`, so every test runs
  there.
- saas-core's e2e suite passes on its staging stack (real gateway, Caddy, MongoDB 7, Redis 7, mutual TLS)
  with this port alone, unchanged: every one of the 191 tests and subtests the original stack passes. It
  also passes with all five ports together.
- Not covered here: the Google Maps calls against the real service.

## Staging test against the real saas-core stack

`ports/saas-user/staging/docker-compose.weft.yml` swaps the original user-service for this port in
saas-core's staging stack, with the legacy token filled from the stack's own `INTERNAL_SERVICE_TOKEN`
and `PHOTO_SIGNING_SECRET` defaulting to its `JWT_SECRET`:

```sh
OVERLAYS="$PWD/ports/saas-chat/staging/docker-compose.weft.yml $PWD/ports/saas-notification/staging/docker-compose.weft.yml $PWD/ports/saas-gateway/staging/docker-compose.weft.yml $PWD/ports/saas-auth/staging/docker-compose.weft.yml $PWD/ports/saas-user/staging/docker-compose.weft.yml" \
  bash bench/saas-core/run.sh weft
```

The stack must sign with Ed25519 (`JWT_SIGNING_KEYS` and `JWT_PUBLIC_KEYS` set in its environment).

## What it exposed in weft

Findings from writing this port (nothing was changed in the kit for it):

1. **No atomic set-if-absent in `kv.Store`** ([#149](https://github.com/omarmaarouf18/weft/issues/149)).
   Idempotency keys and the location throttle's in-flight lock are built on `ratelimit.Store` plus a `kv`
   entry; it works but two stores must stay in step and the original's key names cannot be reused.
2. **The fakes every port rewrites** ([#150](https://github.com/omarmaarouf18/weft/issues/150)): a KV that
   can be made to fail and emptied, a limiter store with `Flush`, tokens with chosen claims (expired,
   wrong role) and the peer-certificate stub. About 250 lines in this port's `testenv_test.go`.
3. **A third copy of the signed, encrypted photo storage** ([#137](https://github.com/omarmaarouf18/weft/issues/137)):
   `internal/docstorage` is the same package the auth port carries.
4. **Legacy headers and absolute URLs need glue** ([#143](https://github.com/omarmaarouf18/weft/issues/143)):
   the original builds absolute URLs while `svcclient.NewRequest` takes a relative path, so a 30-line
   `peerClient` re-targets the request and adds `X-Internal-Token` when `LEGACY_INTERNAL_TOKEN` is set.
5. Already filed and met again: [#146](https://github.com/omarmaarouf18/weft/issues/146) (certificate
   allow-lists per route come from configuration and are hand-rolled here too),
   [#147](https://github.com/omarmaarouf18/weft/issues/147) (the gateway certificate stands for public
   traffic), [#148](https://github.com/omarmaarouf18/weft/issues/148) (a negative `MaxRetries` returns
   `(nil, nil)` for GET and HEAD, so the peers are built with the defaults) and
   [#138](https://github.com/omarmaarouf18/weft/issues/138) (binary size).
