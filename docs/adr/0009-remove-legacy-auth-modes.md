# 0009: Remove legacy shared-secret authentication modes

- Status: accepted
- Date: 2026-12-10
- Supersedes: 0003; amends 0006 and 0007

## Context

The framework previously supported HS256 access tokens with one shared signing secret and shared HTTP/gRPC headers for service identity. Those modes let every holder mint or impersonate identities and keep legacy callers outside the certificate-based trust model.

The decision is part of the v1 API freeze: legacy modes are removed rather than deprecated.

## Decision

- Access-token signing and verification use Ed25519 only. Issuers hold signing keys; verifiers use fixed public keys or JWKS.
- Service-to-service and gateway-to-service identity use mutual-TLS certificates only outside dev.
- Shared auth headers and shared-secret token configuration are not supported. There are no compatibility shims or deprecation aliases.
- In `APP_ENV=local|test`, transport may use plain HTTP for development. Internal routes use the existing dev allow path; production requires verified certificates and mTLS.
- The saas-chat port verifies Ed25519 tokens through `s.TokenVerifier()` and protects internal routes with `s.ServicesOnly(...)`.

## Migration

- Replace shared token signing configuration with `JWT_SIGNING_KEYS` (issuer) or `JWT_PUBLIC_KEYS`/`JWT_JWKS_URL` (verifier).
- Replace attachment-link signing fallbacks with `ATTACHMENT_SIGNING_SECRET` or `DOCUMENT_SIGNING_SECRET`.
- Replace `GatewayOnly`/`InternalOnly` route protection with `BehindGateway` and `s.ServicesOnly(...)`.
- In production, issue certificates for each service and name every service by its first DNS SAN or CN.

## Consequences

Removing these modes closes algorithm confusion and cross-service impersonation. It is a breaking API/configuration change at the v1 boundary and is therefore not frozen as a supported compatibility surface.
