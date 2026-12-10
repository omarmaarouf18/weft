# 0006: Ed25519 access tokens with key ids and rotation

- Status: accepted (supersedes 0003; amended by [0010](0010-remove-legacy-auth-modes.md))
- Date: 2026-12-03

## Context
With HS256 every service that verifies tokens holds the signing secret. One compromised service,
or one leaked environment, can mint a token for any user and role, and the secret cannot change
without signing everyone out at once. The one-time-code hashes were keyed from the same secret.

## Decision
- The issuer (auth) signs with Ed25519. Only it holds private keys (`JWT_SIGNING_KEYS`, a secret).
  Every other service verifies with public keys: fixed (`JWT_PUBLIC_KEYS`) or fetched from the
  issuer's JWKS (`JWT_JWKS_URL`, refreshed when stale or when a token names a new key, at most once
  per 30 s, cached keys kept while the issuer is unreachable, fail closed with nothing cached).
- Every token carries a key id (`kid`); the algorithm is pinned per key set, so HS/EdDSA confusion and
  `alg: none` are refused. Rotation: add a new key first in `JWT_SIGNING_KEYS`, keep the old one after
  it until the longest token has expired, then remove it. `weft keys` generates keys.
- One-time codes have their own key (`OTP_KEY`).
- HS256 remains only as an explicit legacy mode (`JWT_ALGORITHM=HS256` with `JWT_SECRET`) for
  services that must verify tokens from an issuer that has not moved yet. `JWT_SECRET` alone never
  selects it. *Amended by [ADR 0010](0010-remove-legacy-auth-modes.md): the legacy mode is removed;
  tokens are Ed25519 only.*

## Consequences
A compromised service can no longer forge identities. Verifiers depend on the issuer's keys being
distributed (config or JWKS over mutual TLS). Breaking: `jwt.Options.Secret` is replaced by
`jwt.Options.Keys`; services build their verifier with `s.TokenVerifier()`.
