# Dependencies

weft v1 inherits every direct dependency of `kit` and the drivers: a consumer who imports a library
module gets these modules in their build, and a dependency that appears in an exported signature is
part of the v1 API. This page records why each one is acceptable, so adding or replacing one is a
reviewed decision (AGENTS.md rule 10: prefer the standard library, justify the rest).

Reviewed against the module graph on 2026-12-07 (release dates come from the Go module proxy).

## Rules

1. **Direct dependencies of a library module (`kit`, `drivers/*`) are pinned to a tagged release.**
   A pseudo-version (`vX.Y.Z-0.2024...-abcdef123456`) is allowed only with a reason in the
   "Exception" section below, and is revisited when a tag appears. Pseudo-versions that Go itself
   chooses for indirect dependencies (for example `google.golang.org/genproto/...`) are not direct
   dependencies and are exempt.
2. **A new direct dependency needs a row here and a sentence in the commit message** saying what
   standard-library or existing alternative was rejected and why.
3. **A dependency type in an exported signature is part of the API.** Prefer wrapping it. The
   places where this already happens are listed in "Dependency types in the exported API" and are
   input to the API audits (#7, #8, #9).
4. **Licenses must be permissive** (MIT, BSD, ISC, Apache-2.0). Anything else needs the owner's decision.
5. **Bumps go through the gate** (`make check`, including govulncheck). Tools are pinned at least 14
   days after release (`tools/versions.env`); libraries follow dependabot's weekly grouped PRs.

## Direct dependencies of the library modules

| Module | Version | Used by | What for | Why it is acceptable | Maintenance (proxy data, 2026-12-07) |
|---|---|---|---|---|---|
| `github.com/golang-jwt/jwt/v5` | v5.4.0 | `kit/auth/jwt`, `kit/testutil` (tests only: `Tokens.IssueClaims`) | Signing and verifying Ed25519 tokens: header and claim parsing, algorithm allow list, time validation | Writing JWT parsing ourselves is a security risk and the standard library has none. MIT. The kit pins the accepted algorithms (`WithValidMethods`) and key handling stays in `kit/auth/jwt` | Community-maintained `golang-jwt` organisation; v5.4.0 released 2026-11-30, latest |
| `github.com/gorilla/websocket` | v1.5.4-0.20240701034025-d67f41855da4 (untagged, see Exception) | `kit/ws` (server side only); tests in `services/notification`, `ports/saas-chat` | WebSocket upgrade, framing, ping/pong | The standard library has no WebSocket. BSD-2-Clause. The type does not appear in the kit's exported API, so it can be replaced after 1.0 without a breaking change | Latest tag v1.5.3 released 2024-06-14; the default branch last changed 2025-03-19. Mature, but slow-moving and untagged for two and a half years |
| `github.com/sony/gobreaker/v2` | v2.4.0 | `kit/resilience` (behind `kit/svcclient`, and the gateway port's proxy transport) | Circuit breaker around outbound HTTP calls | A correct breaker with half-open handling is small but easy to get wrong, and the v2 generic API fits `*http.Response`. MIT. Tiny (no transitive dependencies) | v2.4.0 released 2026-01-01, latest |
| `go.uber.org/goleak` | v1.3.0 | `kit/auth/jwt`, `kit/bus`, `kit/ws` tests only | Fails a test that leaves a goroutine running | The standard library can count goroutines but not tell a leaked one from the runtime's and the test runner's own, nor say where it was started. MIT. Test-only, never in a consumer's build | v1.3.0 released 2023-10-24, latest |
| `go.opentelemetry.io/otel` | v1.48.0 | `drivers/grpc` | Trace context propagation and tracer lookup in the gRPC interceptors (the API only). HTTP and bus tracing live in `drivers/otlp`; `kit/obs` and `kit/bus` only expose a dependency-free hook (`obs.UseTracing`) | The API package is the vendor-neutral standard. Apache-2.0. Stable 1.x API with its own compatibility promise | Active CNCF project; v1.48.0 released 2026-12-03, dependabot will propose it |
| `go.opentelemetry.io/otel/trace` | v1.48.0 | `drivers/grpc/grpcx` | Span creation in gRPC interceptors | Same module family and policy as `otel` | As above |
| `go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp` | v0.73.0 | `drivers/otlp` | Server handler and client transport instrumentation (spans, propagation), installed through `obs.UseTracing` | Reimplementing correct HTTP tracing is not worth it. Apache-2.0. Opt-in: it and `httpsnoop` add about 1.9 MiB to a binary and about 34 allocations per request, so only a service that links `drivers/otlp` pays for them. Not in the exported API | v0.x by design (the contrib module is not yet 1.0); v0.73.0 released 2026-12-05 |
| `google.golang.org/grpc` | v1.86.0 | `drivers/grpc` (its own module; `kit` does not require it) | gRPC server and client, health service | The standard for service-to-service RPC with mTLS and the one the ecosystem (OTLP, protobuf codegen) assumes. Apache-2.0. Stable 1.x with a published compatibility policy | Active; v1.85.0 released 2026-10-27, latest |
| `github.com/redis/go-redis/v9` | v9.24.1 | `drivers/redis` | Redis client for the bus (streams), kv, pub/sub and rate limits | The official, widely used client with cluster, TLS and streams support. BSD-2-Clause. Only the redis driver imports it, so the kit stays free of it (ADR 0005) | Kept on the latest release for security fixes. Since v9.24 a plain `Client` statically reaches the cluster router, multi-DB and client-side cache code (through `AutoPipeliner`), which adds about 1.8 MiB to a service binary even though the kit never calls it; this is reported upstream rather than worked around by pinning |
| `github.com/alicebob/miniredis/v2` | v2.41.0 | `drivers/redis` tests only | In-process Redis for unit tests | Lets the conformance suites run without Docker. MIT. Test-only, never in a consumer's build | v2.41.0 released 2026-11-25, latest |
| `go.mongodb.org/mongo-driver/v2` | v2.10.1 | `drivers/mongo` (and the services, example and port that use MongoDB directly) | MongoDB client for the Mongo driver | The official driver. Apache-2.0. Only the mongo driver imports it among library modules | v2.10.1 released 2026-11-19, latest |
| `go.opentelemetry.io/otel`, `.../otel/trace`, `.../otel/sdk` | v1.48.0 | `drivers/otlp` | Span data and SDK interfaces for the OTLP exporter | The driver implements an exporter on top of the SDK so the kit stays free of the SDK. Apache-2.0 | As above |

Notes:

- The library modules' dependencies together are what `go mod graph` shows in a consumer's build.
  Consumers that use only `kit` do not receive go-redis, the Mongo driver or the OTel SDK
  (ADR 0005).
- `tools/weft` has no third-party dependencies.
- Applications in this repo (`services`, `examples/orders`, `ports/saas-chat`, `ports/saas-notification`, `ports/saas-gateway`, `ports/saas-auth`, `ports/saas-user`) also depend directly on
  `mongo-driver/v2` and, for tests or the notification hub, `gorilla/websocket`. `ports/saas-auth` also
  imports `golang-jwt/jwt/v5` and `golang.org/x/crypto/bcrypt` in its tests only (to forge expired
  tokens and to seed password hashes), and `ports/saas-user` imports `golang-jwt/jwt/v5` in its tests only (to
  sign expired tokens); all are already pinned above. They are not
  imported by consumers, so they are not part of the v1 API, but they share the pins above.

## Exception: gorilla/websocket pseudo-version

`kit`, `services` and `ports/saas-chat` require
`v1.5.4-0.20240701034025-d67f41855da4`, an untagged commit after v1.5.3. **It is deliberate, and it
must stay until upstream tags a release that contains it.**

- **Why not the tag.** The latest tag, v1.5.3, is affected by Go vulnerability
  [GO-2026-6278](https://pkg.go.dev/vuln/GO-2026-6278) (GHSA-w67g-5rqw-f597): WebSocket mask keys
  came from a weak pseudo-random generator. The advisory lists the affected range as "from v1.5.3
  before v1.5.4-0.20240701034025-d67f41855da4" and 18 affected symbols, among them
  `Upgrader.Upgrade`, `Conn.ReadMessage` and `Conn.WriteMessage`, which `kit/ws` calls. The gate's
  govulncheck stage blocks any finding reachable from weft code, so v1.5.3 would fail `make check`
  and CI. The fix is commit `d67f418`; there is no tag containing it.
  `scripts/update-deps.sh` re-applies this pin after `go get -u`, which would otherwise move it back.
- **Weft itself is not exposed.** In the pinned source `newMaskKey()` is called only when writing
  as a client (`!c.isServer`), and `kit/ws` is server-side only, so a weak mask key cannot be
  produced by the kit. The exception exists to keep govulncheck clean, for weft's own gate and for
  any consumer who runs it on a project that imports `kit/ws`, not because weft is exposed.
- **Behaviour that comes with it.** Besides the fix, the commits between v1.5.3 and `d67f418` are
  clean-ups (`io/ioutil`, `http.NewResponseController`) and two behaviour changes. Subprotocol
  negotiation follows the **client's** order; `kit/ws` therefore chooses the subprotocol itself, in
  the order of `Options.Subprotocols`, so its documented behaviour does not depend on the library
  (`TestSubprotocolServerPreference`). And a request without `Upgrade: websocket` is answered `426`
  instead of `400`; nothing in weft depends on the status code.
- **Revisit at the first release candidate (#30).** Decide there whether an untagged dependency
  ships in 1.0 and record the outcome in this section. Moving to a tag is the better outcome if
  upstream has tagged a release containing `d67f418` by then (delete the pin in
  `scripts/update-deps.sh` at the same time). If not, either accept the exception for 1.0 or swap
  to the fallback below first. "When upstream tags" may never happen, so the date is the RC, not
  the tag.
- **Why it is acceptable for 1.0.** `gorilla/websocket` is not in any exported signature of the kit
  (only `kit/ws` imports it), so swapping it later is an internal change, not a breaking one.
  Consumers of `kit` receive the pseudo-version through Go's minimal version selection and it is
  fetchable like any tag.
- **Alternative considered:** `github.com/coder/websocket` has an active release history and a
  context-first API. Switching rewrites how `kit/ws` reads and writes connections and its tests
  for no defect other than the missing tag, so it was not done here (the issue says not to replace
  a dependency unless the review concludes it must). It is the fallback if upstream stays untagged.

## Dependency types in the exported API

These are the places where a third-party type is part of a weft v1 signature. Changing the
dependency's major version, or replacing it, would be a breaking change for consumers. The API
audits decide whether to keep, wrap or document each.

| Package | Identifier | Third-party type |
|---|---|---|
| `kit/auth/jwt` | `Claims` (embedded, and `auth.ClaimsFrom` / `auth.WithClaims` carry it) | `jwt/v5.RegisteredClaims` |
| `drivers/grpc/grpcx` | `Dial`, `ServerOptions.Extra`, `ClientOptions.Extra`, `Server` (embeds `*grpc.Server`) | `*grpc.ClientConn`, `grpc.ServerOption`, `grpc.DialOption`, `*grpc.Server` |
| `drivers/grpc` | `(*Driver).Dial` | `*grpc.ClientConn` |

`gorilla/websocket`, `otelhttp` and the OpenTelemetry API do not appear in exported signatures.

## Indirect pseudo-versions

These remain in `go.mod` as `// indirect` and are chosen by the dependencies that need them, not by
weft: `google.golang.org/genproto/googleapis/rpc` (grpc), and, for the Mongo driver,
`github.com/youmark/pkcs8`. They are re-evaluated whenever the parent dependency is bumped.

## How dependencies are maintained

- **Dependabot** (`.github/dependabot.yml`) opens weekly grouped minor and patch PRs against `dev`
  for `kit`, `services`, `examples/orders`, `tools/weft`, the four drivers, `ports/saas-chat`, `ports/saas-notification`, `ports/saas-gateway`, `ports/saas-auth` and `ports/saas-user`.
  (The drivers and the port were missing before this review, so the modules consumers import beside
  the kit received no automatic bumps or security PRs.)
- **govulncheck** runs on every module in the gate (`make check`) and in CI; only findings reachable
  from weft code block a merge.
- **gitleaks and gosec** scan the tree; **actionlint** covers workflows.
- A bump of a dependency that appears in the table above updates the row's version in the same PR.
