# 0010: Remove the legacy shared-secret authentication modes

- Status: accepted
- Date: 2026-12-10
- Amends: [0006](0006-ed25519-tokens-with-key-rotation.md) (the HS256 legacy mode) and
  [0007](0007-service-identity-from-certificates.md) (the shared secrets kept for dev and legacy systems)

## Context

Two legacy modes survived the move to Ed25519 tokens (ADR 0006) and certificate identity (ADR 0007):

- HS256 access tokens signed with one shared `JWT_SECRET`, selected with `JWT_ALGORITHM=HS256`
  (`jwt.SharedSecret`). Every holder of the secret can mint any token.
- Shared headers for service identity: `X-Gateway-Secret` (`GATEWAY_SECRET`, `auth.GatewayOnly`) and
  `X-Internal-Token` (`INTERNAL_SERVICE_TOKEN`, `auth.InternalOnly`). Every holder of the secret can pass
  as the gateway or as any service.

The v1 compatibility policy ([ADR 0008](0008-v1-compatibility-policy.md)) would freeze whatever exists
at `v1.0.0`. The owner decided on 2026-12-07 (#12) to remove both modes before then, with no
deprecation period and no migration guide, because every service that uses them moves to the new
layout.

## Decision

1. Access tokens are Ed25519 (EdDSA) only. The issuer holds `JWT_SIGNING_KEYS`; verifiers use
   `JWT_PUBLIC_KEYS` or `JWT_JWKS_URL`. Every key set accepts EdDSA only, so an HS256 token is refused
   whatever key it was signed with.
2. Callers are identified only by their verified mutual-TLS certificate. `auth.GatewayOnly`,
   `auth.InternalOnly`, the header constants and the `InternalToken` / `Secret` options of `auth`,
   `grpcx`, `svcclient` and `service.Config` are removed, with no shims.
3. Dev (`APP_ENV=local|test`) has no TLS, so callers there have no certificate. The dev path is
   explicit and gated on `config.Env.Dev()`:
   - `Service.ServicesOnly` sets `auth.ServiceOptions.AllowWithoutCertificate` only in dev: a caller
     without a certificate is let through unnamed (`auth.ServiceFrom` returns `""`). The zero value of
     `auth.ServiceOptions` refuses such callers with 401, so options built by hand fail closed.
   - `BehindGateway` requires the gateway's certificate outside dev and allows direct calls in dev.
   - The gateway still never forwards `/internal/` paths, in dev too.

   Outside dev nothing changes: a caller without a verified certificate is refused.
4. The removed settings stop a service at start-up instead of being ignored: `service.LoadConfig`
   reports `JWT_SECRET`, `GATEWAY_SECRET` and `INTERNAL_SERVICE_TOKEN` (or their `_FILE` forms) when
   set, and `JWT_ALGORITHM` when set to anything but `EdDSA`, in dev too. The error names the variable
   and its replacement, never the value.
5. The gateway keeps removing `X-Internal-Token` and `X-Gateway-Secret` from client requests. weft no
   longer reads them, but a backend that is not on weft yet may, and a client must never be able to
   forge them through the gateway.

## Replacements

| Removed | Use instead |
|---|---|
| `JWT_ALGORITHM=HS256`, `JWT_SECRET`, `jwt.SharedSecret` | `JWT_SIGNING_KEYS` on the issuer; `JWT_PUBLIC_KEYS` or `JWT_JWKS_URL` on verifiers |
| `auth.InternalOnly`, `INTERNAL_SERVICE_TOKEN` | `s.ServicesOnly(...)` with the narrowest allow list |
| `auth.GatewayOnly`, `GATEWAY_SECRET` | `service.BehindGateway()` and `GATEWAY_IDENTITY` |

## Consequences

- Algorithm confusion and cross-service impersonation through a shared secret are no longer possible.
- This is a breaking change to the Go API, the environment and the services' authentication, made
  before `v1.0.0` (minor bump and a CHANGELOG "Breaking" entry). The removed modes are not part of the
  v1 compatibility surface.
- A deployment that still sets a removed variable fails at start-up with a message naming it.
- `ports/saas-chat` verifies Ed25519 tokens and allows each internal and admin route one saas-core
  certificate (`reviewer-console`, `user-service`, `auth-service`). Running it against saas-core needs
  saas-core's auth-service to sign Ed25519 and its services to accept the `chat-service` certificate
  in place of the internal token (see `docs/ports/saas-chat.md`).
