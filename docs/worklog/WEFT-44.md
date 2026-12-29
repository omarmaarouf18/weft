# WEFT-44: certificate and CA reload without a restart (issue #44)

## Changed
- `kit/tlsx/reload.go`: configs from `ServerConfig`, `ClientConfig` and `TwoIdentities` can be refreshed
  from their files. The files are read at a handshake, at most every 5 seconds, by one handshake at
  a time. Unusable files change nothing and log one warning.
- `kit/service` (listener, admin listener, `HTTPClient`), `kit/svcclient`, `drivers/grpc/grpcx`,
  `services/gateway`, `ports/saas-gateway`, `ports/saas-notification`: use it.
- `docs/OPERATIONS.md`: rotation row, new section "Certificate files are reloaded", theft runbook.

## Decisions
- Before this a running service kept its certificate and CA until a restart (files read once).
- Three additive exported functions, `tlsx.Current`, `tlsx.Listening`, `tlsx.Transport`: `drivers/grpc`, the
  gateway and user code are other modules, and `crypto/tls` has no hook for a client's root CAs.
- Not done with `InsecureSkipVerify` plus `VerifyConnection`, the usual way to refresh a client's CA: it
  loses the name to verify when an upstream is dialled by IP address. The standard verification stays.
- `Transport` replaces the `http.Transport` instead of using `DialTLSContext`, which would offer HTTP/2 for
  WebSocket upgrades through the gateway.
- `LoadServerTLSConfig`, `LoadClientTLSConfig` and `NewClient` still load once.

## Questions for the owner
- The three exported functions are new kit API (additive). Fine to keep them? (work stopped here? no)
- For CHANGELOG: Added: renewed TLS certificates and CA files are used without a restart;
  `tlsx.Current`, `tlsx.Listening`, `tlsx.Transport`.

## Verification (literal output)
`make check` passes (it is what lets this be committed). New tests: rotation of certificate, key and CA on a
running server and client; the removed CA refused both ways; a session ticket of a removed CA
refused (TLS 1.2 and 1.3); five broken rotations; both certificates of a public listener; a running
service and a running gRPC server and client.

## Not verified
- Kubernetes secret volumes (files swapped through a symlink) were not tried; the content is read
  through the path each time.
