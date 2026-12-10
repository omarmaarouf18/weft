# WEFT-3: security and production hardening

Branch `agent/WEFT-3-hardening`, based on `agent/WEFT-2-pluggable-drivers`. **Merge order: WEFT-1,
WEFT-2, WEFT-3.**

## Changed
1. **Secrets from files**: any variable can come from `NAME_FILE` (Docker/K8s secrets); both set is an
   error. (`kit/config`)
2. **Ed25519 tokens** (ADR 0006, supersedes 0003): only auth signs (`JWT_SIGNING_KEYS`); services verify
   with `JWT_PUBLIC_KEYS` or auth's JWKS (`JWT_JWKS_URL` → `/internal/jwks`; public copy at
   `/auth/.well-known/jwks.json`). Key ids and rotation; algorithm pinned per key set; JWKS cached,
   refreshed at most every 30 s, fail closed (503) with nothing cached. `OTP_KEY` is separate.
   HS256 only as explicit legacy (`Ed25519 signing`), used by the chat port. `s.TokenVerifier()`,
   `testutil.NewTokens`, `weft keys`, `weft secret`.
3. **Service identity from mTLS certificates** (ADR 0007): `tlsx.PeerName`; `s.ServicesOnly(names...)`
   (never the gateway unless named), `auth.ServiceFrom`; `BehindGateway` checks `GATEWAY_IDENTITY`'s
   certificate; gRPC allow/deny lists. Shared secrets only for dev or legacy (`ServicesOnly`,
   `certificate gateway auth`). Tested with real mutual TLS (HTTP and gRPC).
4. **File-encryption key rotation**: `DOCUMENT_ENCRYPTION_KEY` keyring, key id in the header and in the
   AEAD data, old (v1) files readable unchanged, `Reencrypt`.
5. **Bus metrics** on every service's bus (`bus_published_total`, `bus_handled_total{outcome}`,
   `bus_handler_duration_seconds`); the wrapper passes `bustest`.
6. **`drivers/otlp`**: OTLP/HTTP JSON trace export on the OpenTelemetry SDK, standard `OTEL_*` variables.
7. Docs: security model rewritten, configuration, operations (metrics, traces, key rotation runbook,
   production checklist), drivers, architecture, README, getting started (run end to end). AGENTS.md
   security rules 4-5. Compose and `.env.example` use JWKS, `JWT_SIGNING_KEYS`, `OTP_KEY`.

## For CHANGELOG.md (owner) — Breaking
- `jwt.Options.Secret` → `jwt.Options.Keys` (`NewSigningKeys`, `NewPublicKeys`, `NewRemoteKeys`,
  `Ed25519 signing keys`). Services read `JWT_PUBLIC_KEYS`/`JWT_JWKS_URL`, not `test signing secret`; auth needs
  `JWT_SIGNING_KEYS` and `OTP_KEY` outside dev. Tokens issued before the switch stop verifying.
- `BehindGateway` checks the gateway's certificate outside dev; `gateway configuration` and
  `service configuration` are no longer required there. Certificates must carry the service name.
- `grpcx` servers outside dev refuse peers without a verified certificate.
- `s.Bus` is wrapped for metrics: type assertions need `bus.Unwrap(s.Bus)`.

## Decisions
- JWKS fetch is rate-limited even when cached keys are stale, so an unreachable issuer never turns
  every request into a blocking fetch; stale keys keep verifying meanwhile.
- `ServicesOnly()` with no names denies the gateway by default: a route for services stays closed even
  if the gateway is compromised or misroutes.
- OTLP in JSON, hand-encoded: the protobuf exporter modules are not available to this offline build;
  the SDK is (new dependency `go.opentelemetry.io/otel/sdk`, only in `drivers/otlp`).
- The gitleaks allowlist accepts the JWKS path (`auth:8080/internal/jwks` reads as key "auth"); it is
  public by design.
- The chat port keeps HS256 and `ServicesOnly`: its issuer and callers are saas-core's services.

## Not verified
- `drivers/otlp` against a real collector: tested against a recording server checking the OTLP/JSON
  shapes. **CI's tidy check may add `go.uber.org/goleak` to `drivers/otlp/go.sum`** (a test
  dependency of the SDK that is not in the offline cache); if CI reports it, run
  `cd drivers/otlp && go mod tidy` with network and commit.
- govulncheck on the new module: offline here; CI runs it.
- The local compose stack with JWKS between containers (needs Docker).
