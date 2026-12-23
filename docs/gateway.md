# Gateway behaviour

What `services/gateway` promises to its clients and to the services behind it. It is part of the
[compatibility policy](COMPATIBILITY.md) (section 2.3): a v1.x release keeps every guarantee on this
page. It may add guarantees and settings; it does not remove or weaken one.

Each guarantee has an id (**G1**, **G2**, ...). `services/gateway/contract_test.go` has one test
per id, and fails when this page lists an id with no test or the other way round. Attack tests
(path normalisation, header smuggling, size limits against hostile input) are a separate set, tracked
in #45; this page is what a correct client and a correct upstream rely on.

## Settings

| Variable | Default | Meaning |
|---|---|---|
| `ROUTES` | required | `prefix=url,prefix=url`, for example `/auth/=http://auth:8443,/orders/=http://orders:8443` |
| `API_PREFIX` | none | a prefix removed before routing, for example `/api/v1` |
| `TRUSTED_PROXIES` | none | addresses of every proxy in front of the gateway (a TLS terminator, and any CDN or load balancer before it) |
| `CORS_ORIGINS` | none | the browser origins allowed, exact |
| `RATE_LIMIT_PER_MIN` | `300` | requests per client address per minute; `0` turns it off |

The shared settings every service reads (ports, TLS, drivers) are in [configuration.md](configuration.md).

## The guarantees

**G1. Routing.** `ROUTES` is a comma-separated list of `prefix=url`. A prefix starts and ends with `/`
and the target is an `http` or `https` URL with a host; anything else, an empty list, or a prefix
that exposes `/internal/`, stops the gateway at start-up and names the entry. The longest matching
prefix wins. `/orders/` also matches `/orders` itself, and does not match `/ordersX`. The path is
forwarded whole, prefix included; a target with its own path (`http://host/admin`) is put in front of
it. A path that matches no route answers `404` with `{"error":"not found"}`.

**G2. API prefix.** With `API_PREFIX=/api/v1`, only paths under `/api/v1/` are routed, and the prefix
is removed before matching and forwarding. Anything else answers `404`. The upstream receives
`X-Forwarded-Prefix` with the prefix and the route's prefix (`/api/v1/orders/`), so it can build
absolute links.

**G3. `/internal/` is never reachable.** A path that is `/internal` or contains `/internal/` (in any
letter case), before or after the API prefix is removed, answers `404`, not `403`: the gateway does not
say the route exists. Internal routes are for service-to-service calls with a certificate
(ADR 0007).

**G4. Encoded path tricks are refused.** A path whose raw form carries an encoded dot or slash
(`%2e`, `%2f`, in either case), or a backslash (raw or `%5c`, which some servers read as a slash),
answers `404` and is never forwarded.

**G5. Shared-secret headers are removed.** `X-Internal-Token` and `X-Gateway-Secret` are deleted
from every client request before it is forwarded, so a backend that still trusts them cannot be
fooled through the gateway (ADR 0010).

**G6. Client address.** The upstream's `X-Forwarded-For` is replaced with one address: the TCP peer,
or, when the peer is listed in `TRUSTED_PROXIES`, the client address the proxies reported in the
`X-Forwarded-For` it sent. That header is read from the right, over all its lines: addresses listed in
`TRUSTED_PROXIES` are skipped and the first other one is the client, so entries a client wrote itself,
which an appending proxy keeps on the left, are never used. When every entry is listed, the leftmost
one is used. If the header is missing, or an entry reached this way is not a plain IP address (no port,
no zone), the peer is used. `X-Real-IP` is set to the same address, and a client's `Forwarded` header
is removed, so no header the upstream reads a client address from can carry a forged one. The rate
limit and the upstream see the same address.

List every proxy between the client and the gateway, and no address that clients themselves connect
from. A missing proxy makes its address the client's; a range that also holds clients lets those
clients choose the address that is used.

**G7. What the upstream receives.** `Host` is the target's host. `X-Request-ID` is the client's when it
is up to 64 characters of letters, digits and `-_.`, otherwise a fresh one, and the same id is on the
response. Method, query string, body, and every other header not named in G5 and G6 (including
`Authorization` and `Cookie`) pass through unchanged.

**G8. Rate limit.** Each client address (G6) gets `RATE_LIMIT_PER_MIN` requests per minute, counted in
the shared store, so the limit holds across gateway instances. The minute starts at the address's first
request, so a client that stays below the limit is never refused. Only requests that matched a route are
counted. The next request answers `429` with `Retry-After` in seconds and
`{"error":"too many requests","code":"rate_limited"}`, and never reaches the upstream. When the store
cannot be reached, or no driver provides one outside dev, every request answers `429` too (fail
closed, [SECURITY.md](SECURITY.md)).

*What the limit is, and is not.* It is one budget per client address, the same for every route. It does
not know who the user is and has no limit of its own per route. Many users behind one address (an office
or school NAT, a mobile carrier) share one budget, so one heavy user can use it up for the others; and
one user who changes address gets a new budget. v1 documents this rather than adding per-user or
per-route settings (they can be added later without breaking anyone). Where you need them:
- **At the edge** (CDN, WAF or ingress in front of the gateway): per-route and per-session limits and
  bot rules. This is the first choice for a login or search route that needs its own, lower budget.
- **In the service**: a per-user limit keyed by the verified token's `user_id`, using the same shared
  store as the gateway: `ratelimit.NewRateLimiter(s.Limits, limit, window, "orders:user")` and
  `CheckAndRecord(claims.UserID)` in a handler after `auth.RequireUser` (it denies when the store is
  down, as the gateway does).
- Raise `RATE_LIMIT_PER_MIN` if your users sit behind shared addresses; set `0` only when an edge limiter
  already does the job.
auth keeps its own, stricter limits for code requests and code guesses (per address and per code), which
do not depend on this setting.

**G9. CORS.** An `Origin` in `CORS_ORIGINS` (compared without regard to case) gets
`Access-Control-Allow-Origin` with that origin, `Vary: Origin` and
`Access-Control-Expose-Headers: X-Request-ID, Retry-After`. Its preflight (`OPTIONS` with
`Access-Control-Request-Method`) is answered by the gateway with `204`, methods
`GET, POST, PUT, PATCH, DELETE, OPTIONS`, headers `Authorization, Content-Type, X-Request-ID` and
`Access-Control-Max-Age: 600`, and is not forwarded or counted against the rate limit. An
`OPTIONS` request from any other origin answers `403`. Other requests from an unlisted origin are
forwarded without CORS headers, so the browser refuses to expose the response. The gateway never
sends `Access-Control-Allow-Credentials`.

**G10. Upstream failure.** An upstream that cannot be reached answers `502` with `{"error":"service unavailable","code":"service_unavailable"}`. Nothing
about the upstream is revealed.

**G11. Streaming.** Responses are passed on as they arrive (server-sent events are not buffered), and
a WebSocket upgrade is passed through, so a client talks to the upstream's socket directly.

**G12. The gateway's own endpoints.** `GET /healthz` is answered by the gateway itself (liveness). The
public listener serves nothing else of its own: `/readyz` and `/metrics` live on the admin listener
(`ADMIN_PORT`, [OPERATIONS.md](OPERATIONS.md)) and answer `404` on the public one.

**G13. Request size.** A request body can be up to 10 MiB on every route. A bigger one is not
forwarded as a success: the request fails.

## What a route must do to be safe behind this gateway

- Authenticate users itself (verify the access token); the gateway does not.
- Trust `X-Forwarded-For` only on requests that came through the gateway, which public routes do when
  they use `BehindGateway` ([SECURITY.md](SECURITY.md)).
- Not rely on the gateway to hide an `/internal/` route's existence from other services: those calls
  never pass through it.
