# Architecture decisions

| ADR | Decision | Status |
|---|---|---|
| [0001](0001-library-plus-ready-services.md) | Small building blocks are a library; big capabilities are ready services; business code is generated then owned | accepted |
| [0002](0002-events-on-redis-streams.md) | Asynchronous events on Redis Streams consumer groups, at-least-once with dead letters | accepted |
| [0003](0003-hs256-shared-secret-jwt.md) | HS256 access tokens with a shared secret, verified in every service | superseded by 0006 |
| [0004](0004-production-is-the-default.md) | Only APP_ENV=local/test relaxes security; everything else is production | accepted |
| [0005](0005-stack-neutral-core-and-drivers.md) | The core holds capability interfaces with memory implementations; databases, caches and brokers are driver modules | accepted |
| [0006](0006-ed25519-tokens-with-key-rotation.md) | Ed25519 tokens: only the issuer signs, services verify with public keys or JWKS, key ids for rotation | accepted, amended by 0010 |
| [0007](0007-service-identity-from-certificates.md) | Services identify each other by their mTLS certificates; per-route allow lists replace the shared token | accepted, amended by 0010 |
| [0008](0008-v1-compatibility-policy.md) | What semver covers from v1.0.0, deprecation, supported versions and the `release/v1` branch (see [COMPATIBILITY](../COMPATIBILITY.md)) | accepted; when the Go floor may be raised is still open (#27) |
| [0009](0009-extensible-driver-contracts.md) | Extend driver capabilities with optional interfaces without breaking existing implementations | accepted |
| [0010](0010-remove-legacy-auth-modes.md) | Remove HS256 shared-secret tokens and the shared-header service auth before v1; dev keeps an explicit, dev-gated path | accepted |
| [0011](0011-revocation-store-generation-marker.md) | A generation marker in the revocation store: when the store loses its data, every earlier token is rejected instead of revoked tokens becoming valid again | accepted |

New ADRs copy `0000-template.md`.
