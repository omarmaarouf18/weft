# Port report: saas-core api-gateway on weft

The third service rebuilt on weft, after [`saas-chat`](saas-chat.md) and
[`saas-notification`](saas-notification.md), as a normal port on the kit (the ready `services/gateway`
is not grown, by the owner's decision).

Code: [`ports/saas-gateway`](../../ports/saas-gateway). Original: `saas-core/services/api-gateway`.

## Size

Counted the same way on both sides (`wc -l` over `*.go`, tests apart).

| | Original | weft port | Change |
|---|---|---|---|
| Production Go lines | 1,691 | 1,373 | −19 % |
| Test lines | 2,740 | 1,536 | (behaviour-level tests, see below) |
| Binary, as the Dockerfile builds it (`-trimpath -ldflags="-s -w"`) | 13.8 MiB | 14.1 MiB (gRPC and OpenTelemetry are opt-in drivers, not linked) | |
| Packages linked | 388 | 327 | |

About 370 of the 1,368 lines are code the port keeps as it was: the semantic-version parser
(`internal/version/semver.go`, 67), the version policy store (172) and the admin audit store (134).
The rest is the contract: routes, proxy, CORS, the two limiters, the version gate and the four admin
handlers. What moved to the kit: configuration loading and the removed-variable check, server and
client mTLS, Redis rate-limit plumbing, security-event shipping, probes, metrics, request ids,
panic recovery and graceful shutdown.

The saving is smaller than the chat port's (−49 %) on purpose: a gateway is almost all contract.

## Contract kept

- Routes `/api/v1/{auth,users,chat,notifications}/` (and the bare path without the trailing slash,
  proxied instead of redirected) go to `AUTH_SERVICE_URL`, `USER_SERVICE_URL`, `CHAT_SERVICE_URL`
  and `NOTIFICATION_SERVICE_URL` with the same defaults; `/api/v1` is removed from the path and
  `X-Forwarded-Prefix` carries the route prefix. Query strings, methods and bodies pass through.
- The client's `X-Internal-Token` is dropped on every route (and `X-Gateway-Secret`, which the
  original did not drop but nothing may forge).
- Streaming responses are not buffered (the SSE stream).
- CORS: `ALLOWED_ORIGIN` as a comma-separated list; an `OPTIONS` request is answered by the gateway
  with 200 (403 for an origin that is not allowed) before the rate limiter, and never reaches a
  backend. Allowed methods unchanged.
- Body limits: 1 MiB, 10 MiB when the path contains `/upload`, `/documents`, `/attachment` or `/photo`.
- Rate limits: 300 requests per minute per client address (prefix `gateway`) and a separate bucket
  of 100 a minute for `/api/v1/notifications/stream` (prefix `gateway-sse`); loopback is exempt; the
  429 body is `{"error":"too many requests, locked out for N seconds"}`.
- Version gate: bypass for `/health`, `/health/internal`, `/` and `/api/v1/admin/version-config*`;
  426 bodies and messages as before (`X-App-Version` missing, malformed, below the minimum); a
  policy that cannot be read lets the request through.
- Resilience toward the backends, from the kit's `resilience` package (the original's own settings):
  two retries of GET and HEAD with jittered backoff, a 5 s timeout per attempt (to the response
  headers; streams are not cut), one circuit breaker per route (opens after 5 consecutive failures,
  half-open after 15 s), POST and the other methods never retried, and an upstream 5xx reaches the
  client with its own status, headers and body (`WithUpstream5xxPassthrough`); the breaker still counts
  it. `GET /health/internal` lists the breaker of each route as the original did.
- Own routes: `GET /health` (`{"status":"ok"}`), `GET /` (`{"service":"api-gateway","version":"0.1.0"}`),
  `GET|PUT /api/v1/admin/version-config` with `X-Admin-Token`, `GET|PUT|POST /admin/version` for the
  reviewer console (reason of 1–1000 characters on writes, partial updates, audit record
  `version.update`, security events `VERSION_CONFIG_CHANGED` and `ADMIN_VERSION_CONFIG_CHANGED`),
  `GET /admin/internal/audit` with the same filters and response shape.
- Same MongoDB database and collections (`gateway_db`: `platform_versions` document `global`,
  `admin_audit`), same Redis limiter prefixes, same `403`/`503` messages on the admin routes.
- One listener with two certificates: callers that dial `api-gateway` get the internal certificate,
  everyone else the external one; client certificates are optional and, when presented, must chain
  to the internal CA (`tlsconf.go`, tested with real handshakes).

## Intentional changes

| Change | Why |
|---|---|
| The internal routes check the caller's certificate, not `X-Internal-Token` | ADR 0010 removed `INTERNAL_SERVICE_TOKEN`. `/admin/version` accepts only `reviewer-console` (plus the reviewer token), `/admin/internal/audit` only `auth-service`, `/health/internal` any service of the internal CA except the gateway. The original accepted any holder of a certificate **and** the shared token on all three. Run with `GATEWAY_IDENTITY=api-gateway`. |
| `GET /health/internal` is guarded by the caller's certificate, not `X-Internal-Token` | saas-core's e2e `GET_Health_Internal` sends `X-Internal-Token` through Caddy and will fail until it is changed to use a certificate. The body is the original's: `{"status":"ok","dependencies":[{"name","state","failures","consecutive_failures","successes"}, ...]}`, one entry per route. |
| `ALLOWED_ORIGIN="*"` is refused outside dev | The original accepted it in every environment. Staging has used it, so the overlay sets exact origins (the e2e suite's `http://localhost:8080` included). |
| CORS `Access-Control-Allow-Headers` is `Content-Type, Authorization, X-Reviewer-Token, X-App-Version, X-Request-ID` | `X-Forwarded-For` and `X-Internal-Token` are gone: a browser has no reason to send them, and the second is dropped anyway. `X-App-Version` is new so a web client can send it. `Access-Control-Allow-Origin` is set only for allowed origins, and the Allow headers only on `OPTIONS`. |
| `/admin/*` is exempt from the version gate | The original gated `/admin/version`: with enforcement on and no `X-App-Version` header the reviewer console got 426 and could not reach the one switch that turns enforcement off. |
| The version policy is cached for `VERSION_CACHE_TTL` (default 5 s) | The original read MongoDB on every request (a `FindOne` before every proxied call). The instance that saves a change sees it at once; another instance on the first requests after 5 s: the gate answers from the policy it has and reads MongoDB in the background, so a slow or unreachable database never delays the API (the original waited for each read, up to its timeout). `0` reads on every request, as the original did, until a read fails. The admin routes always read MongoDB, so a partial update never starts from a cached policy. |
| One client address in `X-Forwarded-For` and `X-Real-IP` | The original forwarded the whole chain and, for an untrusted peer, wrote `RemoteAddr` with its port into the header. `TRUSTED_PROXY_IPS` keeps IPs and CIDR ranges and now refuses garbage at startup. Behind a trusted proxy the client is the rightmost address not in that list, not the first one, so list every proxy in front. |
| Paths with `%2x` escapes or a backslash answer 404 | The ready gateway's hardening (#99); the original forwarded them. |
| An outage of the limiter store answers 503 with `Retry-After: 30` | The original answered 429 "too many requests", which blames the client for our outage. The request is still denied; the 429 for a real limit is unchanged. saas-core's mobile app keeps sharing the courier's location after a 429 but stops on any other error (`employee_location_provider.dart`), so during an outage a courier has to start sharing again: let the app treat 503 like 429 before this gateway serves production. |
| Auth-service failures on reviewer verification: 5xx → 503, unreachable → 502, other statuses → 401 | The original answered 401 "invalid reviewer token" for a 5xx. |
| `ADMIN_API_TOKEN` must pass the kit's secret-strength rule outside dev | Same rule as every kit secret. |
| The transport ignores `HTTP_PROXY`/`HTTPS_PROXY` | Internal traffic must not leave the mesh because a container has a proxy variable (found when a smoke test on a machine with a proxy sent a dial through it). |
| Probes: `/healthz` on the public port, `/readyz` and `/metrics` on `ADMIN_PORT` | The kit's, for a public listener. `GET /health` stays for saas-core's tooling. |
| Mongo is required outside dev | The original fell back to memory when `MONGO_URI` was unset in any environment; policy changes then vanished on restart. |

## Migration notes

- **Both shared secrets are still needed while a backend is the original service.** The original
  auth, user and chat services require `X-Gateway-Secret` on every call and auth-service requires
  `X-Internal-Token` on `/auth/reviewer/verify`. The kit refuses `GATEWAY_SECRET` and
  `INTERNAL_SERVICE_TOKEN`, so the port reads them under other names, both off by default:
  `LEGACY_GATEWAY_SECRET` (sent to the backends) and `LEGACY_INTERNAL_TOKEN` (sent to auth-service
  on reviewer verification). Remove them when the backends are ported ([#143](https://github.com/omarmaarouf18/weft/issues/143)).
- Reviewer verification goes to `/internal/reviewer/verify` (the weft auth port, which accepts the
  gateway certificate there only). While `LEGACY_INTERNAL_TOKEN` is set the gateway uses the original
  `/auth/reviewer/verify` with the token instead, because the original auth-service has no such path.
- Blank `GATEWAY_SECRET`, `INTERNAL_SERVICE_TOKEN` and `JWT_SECRET` for the port itself (the kit stops
  at startup if they are set).
- Certificates: `GATEWAY_IDENTITY=api-gateway`; `TLS_CERT_PATH`/`TLS_KEY_PATH`/`TLS_CA_PATH` are the
  internal pair and CA as before; the external pair moves from `EXTERNAL_TLS_CERT_PATH`/`_KEY_PATH`
  to `PUBLIC_TLS_CERT_PATH`/`PUBLIC_TLS_KEY_PATH`. The console and auth-service keep dialling
  `https://api-gateway:<port>`.
- Database: set `MONGO_DATABASE=gateway_db` (the original read `GATEWAY_MONGO_DATABASE`, default
  `gateway_db`; the kit's default would be `api_gateway`, an empty database).
- Image: release builds publish `ghcr.io/omarmaarouf18/weft-saas-gateway`
  (`.github/workflows/images.yml`).
- Memory in production: the original runs under `mem_limit: 32m`, `GOMEMLIMIT=25MiB`. The port's
  runtime memory has not been measured (no Docker in the session that wrote it); run the benchmark
  (`bench/saas-core`) before pinning it with that limit.
- `-check-env` validates the gateway's own variables too (`ADMIN_API_TOKEN`, the four route URLs,
  `TRUSTED_PROXY_IPS`, `ALLOWED_ORIGIN`, `VERSION_CACHE_TTL`) through `service.WithConfigCheck`, without
  connecting to anything. The kit reads the certificate files too, so saas-core's CD pre-flight,
  which passes placeholder paths, needs the real ones. It writes `check-env: ok` or one
  `check-env: <problem>` line per problem (the kit's format; the original printed its own text).

## Stability evidence

- Resilience (new tests, in the port and in `kit/resilience`): a GET is retried until the backend answers
  (three attempts), a GET whose backend keeps answering 503 gets that answer back unchanged after the
  retries (status, headers, body), a POST is never retried, five failures open the route's breaker so the
  next call is the gateway's own 502 without reaching the backend while the other routes keep working,
  and `/health/internal` reports `open` for that route only. In the kit: a `RoundTripper` never returns a
  response together with an error, passthrough keeps the open body, two breakers with one name do not
  share counts, a stream survives its body read, and a protocol upgrade is not wrapped.
- Kit options used by the port, with their own tests in the kit: `-check-env` reports a missing
  `ADMIN_API_TOKEN` or a bad `TRUSTED_PROXY_IPS` (here too: the port's test fails if it would not), the
  body limit by path, and the two-identity listener with real handshakes (internal name → mesh
  certificate, other names → public certificate, optional client certificates from the internal CA only).
- `go test -race` (all packages): routing and prefix stripping for all four routes and the bare
  paths; the header rules (client copies of `X-Internal-Token`/`X-Gateway-Secret` dropped, one client
  address, forged `X-Forwarded-For` ignored from an untrusted peer); the legacy-secret shim on and
  off; path guard; backend down → 502 without leaking the address; upstream 5xx passed through; an
  unbuffered stream; CORS (preflight allowed and refused, echo only for allowed origins, wildcard only
  in dev); body limits for ordinary and upload paths; the 300/min and 100/min limiters, their
  isolation from each other, loopback exemption, the 429 body and the 503 when the
  limiter store is down; the whole version gate (off,
  missing, malformed, below, at and above the minimum, the bypass list, the console still reachable
  while enforcing); the admin version-config endpoint (credentials, validation, revision); the
  reviewer endpoint (verification outcomes including 429 passthrough and outages, reason rules,
  partial updates, audit trail); the audit list filters; the certificate matrix of the three internal
  routes; the TLS listener with real handshakes (two identities by SNI, optional client certificates,
  a certificate from another CA refused); the client address table (IPs, CIDR ranges, IPv6,
  IPv4-mapped, garbage); startup errors, including the removed shared secrets.
- Store contract tests (version policy and audit records): the same assertions run on the in-memory
  store and on MongoDB when `TEST_MONGO_URI` is set (CI has `mongo:7`), plus a MongoDB-only test of
  seeding, two instances sharing one policy, the TTL, and serving the last policy while MongoDB is
  down. **Not run in the session that wrote the port** (no MongoDB there): CI is the first run on
  MongoDB.
- A built binary was started in dev and queried with curl (`/health`, `/`, a refused admin token,
  a preflight, an unreachable backend, the audit list).
- saas-core's e2e suite passes on its staging stack (real Caddy, MongoDB 7, Redis 7, mutual TLS) with
  this port alone and with all five ports together: every one of the 191 tests and subtests the original
  stack passes, with `GET_Health_Internal` adapted as described below.

## Staging test against the real saas-core stack

`ports/saas-gateway/staging/docker-compose.weft.yml` swaps the original api-gateway for this port in
saas-core's staging stack, with the legacy shims filled from the stack's own `GATEWAY_SECRET` and
`INTERNAL_SERVICE_TOKEN`. Combine it with the other overlays:

```sh
OVERLAYS="$PWD/ports/saas-chat/staging/docker-compose.weft.yml $PWD/ports/saas-notification/staging/docker-compose.weft.yml $PWD/ports/saas-gateway/staging/docker-compose.weft.yml" \
  bash bench/saas-core/run.sh weft
```

`WEFT_GATEWAY_ORIGINS` overrides the allowed browser origins. Expected difference from the e2e
suite until it is updated: the 200 case of `GET_Health_Internal` sends `X-Internal-Token` through Caddy
instead of calling the gateway with a service certificate.

A caller without a certificate gets 403 on `/health/internal`, `/admin/version` and
`/admin/internal/audit`, as in the original, also when the stack runs with `APP_ENV=local`.

## What it exposed in weft, and what was done

Findings from writing this port. The first four were gaps in the kit, not in the port, and are fixed
in the kit (`kit/resilience`, `service.WithConfigCheck`, `service.WithBodyLimit`,
`service.WithInternalIdentity`), so the port carries no copy of that code:

1. **Retries and breaker were unreachable** ([#139](https://github.com/omarmaarouf18/weft/issues/139)):
   the code existed in `kit/internal/resilience` and the port could not import it. It is now the public
   (experimental) `kit/resilience` package: no `gobreaker` types, no package-level registry (each client
   or round tripper reports its own breaker with `Stats()`), a `RoundTripper` that returns no response
   together with an error, and `WithUpstream5xxPassthrough`, which the original gateway needed so that an
   upstream 503 reaches the client unchanged. `svcclient` runs on the same code.
2. **`-check-env` could not see a service's own configuration** ([#140](https://github.com/omarmaarouf18/weft/issues/140)):
   `service.WithConfigCheck`.
3. **`PublicListener` had one identity** ([#141](https://github.com/omarmaarouf18/weft/issues/141)):
   `service.WithInternalIdentity(name)` serves the mesh certificate to callers that dial that name and
   accepts optional client certificates; the port's replacement of `s.ServerTLS` is gone.
4. **Body limits by prefix only** ([#142](https://github.com/omarmaarouf18/weft/issues/142)):
   `service.WithBodyLimit(func(path) int64)`; the port's second middleware that undid the kit's
   "10 MiB everywhere" is gone.
5. **Migrating next to original services needs the removed shared secrets** ([#143](https://github.com/omarmaarouf18/weft/issues/143)):
   a decision, not a task; the shims stay off by default and go when the backends are ported.
6. **`services/gateway` trusts exact IPs only** ([#144](https://github.com/omarmaarouf18/weft/issues/144)):
   a bug of the ready gateway, not of this port (the port parses IPs and CIDR ranges); the ready services
   are not changed for the ports.
7. **The default database name follows the service name** (`api_gateway`, not `gateway_db`). Every
   port has to set `MONGO_DATABASE` to keep the original's data. Not filed: a consequence of the
   kit's convention, handled in the overlay and above.
