# 0007: Service identity from mutual-TLS certificates

- Status: accepted (amended by [0010](0010-remove-legacy-auth-modes.md))
- Date: 2026-12-03

## Context
Services authenticated each other with one shared `INTERNAL_SERVICE_TOKEN`, and the gateway with one
shared `GATEWAY_SECRET`. Every service held both: one compromised service could call every internal
route of every other service and impersonate the gateway. Yet mutual TLS was already mandatory
outside dev, so every caller already proved who it is during the handshake.

## Decision
- A service's identity is the first DNS SAN (else the CN) of its verified client certificate
  (`tlsx.PeerName`). Certificates come from the internal CA, one per service, named after it.
- Internal routes use `s.ServicesOnly(names...)`: only the named services may call (none named: any
  service of the CA), the gateway never, unless named. Handlers see the caller with
  `auth.ServiceFrom`. gRPC servers apply the same rule.
- `BehindGateway` services accept public routes only from the certificate named `GATEWAY_IDENTITY`
  (default `gateway`).
- Outside dev a caller without a verified certificate is refused. The shared secrets remain for dev
  (no TLS) and for systems without service certificates (`auth.InternalOnly`, `auth.GatewayOnly`).
  *Amended by [ADR 0010](0010-remove-legacy-auth-modes.md): the shared secrets are removed; dev uses
  an explicit, dev-gated path for callers without a certificate.*

## Consequences
Least privilege between services is expressed per route and enforced cryptographically; revoking a
service is revoking its certificate. `GATEWAY_SECRET` and `INTERNAL_SERVICE_TOKEN` are no longer
required outside dev. Certificates must carry the service name; the gateway's must match
`GATEWAY_IDENTITY`.
