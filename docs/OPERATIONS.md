# Operations

## Ports

| Port | What |
|---|---|
| `PORT` (8080) | HTTP API, plus `/healthz`; `/readyz` and `/metrics` too, except on the gateway |
| `GRPC_PORT` (9090) | gRPC, only when the service registers gRPC services |
| `ADMIN_PORT` (9100) | gateway only: `/healthz`, `/readyz`, `/metrics` (keep internal) |

## Probes

- Liveness: `GET /healthz` (or `/app -healthcheck` inside the container).
- Readiness: `GET /readyz` runs every driver's check (connection ping) with a 2 s bound each. During shutdown it fails
  first, then `DRAIN_DELAY` (5 s) passes, then listeners stop and in-flight requests finish within
  `SHUTDOWN_TIMEOUT` (20 s).

## Metrics (Prometheus text format)

| Metric | Labels |
|---|---|
| `http_requests_total` | service, route (ServeMux pattern), method, code (2xx...) |
| `http_request_duration_seconds` | service, route, method |
| `http_requests_in_flight` | service |
| `grpc_server_handled_total` | service, method, code |
| `grpc_server_handling_seconds` | service, method |
| `bus_published_total` | service, topic, result (ok, error) |
| `bus_handled_total` | service, topic, group, outcome (ok, retry, dead_letter) |
| `bus_handler_duration_seconds` | service, topic, group |

Alert on a rising `outcome="retry"` or any `outcome="dead_letter"`: a consumer is failing.

## Traces

Add the `otlp` driver and set `OTEL_EXPORTER_OTLP_ENDPOINT`: spans of HTTP, gRPC, service calls and
bus messages go to the collector, linked across services by the propagated trace context.

## Logs

JSON on stdout in production (text in dev), one line per event, tagged with `service`; request ids in
`X-Request-ID` link a request across services. Security events have `msg=security_event`.

## Production checklist

- [ ] `APP_ENV=production` (or anything but local/test)
- [ ] Internal CA, and per-service cert + key (`TLS_CERT_PATH`, `TLS_KEY_PATH`, `TLS_CA_PATH`) whose
  first DNS SAN is the service name; the gateway's matches `GATEWAY_IDENTITY`
- [ ] auth: `JWT_SIGNING_KEYS` (`weft keys`) and `OTP_KEY` (`weft secret`), mounted as files
  (`*_FILE`); every other service: `JWT_JWKS_URL` (https) or `JWT_PUBLIC_KEYS`
- [ ] Internal routes allow only the services that need them (`s.ServicesOnly("billing")`)
- [ ] Every datastore and broker behind a driver uses authentication and is reachable only from the
  internal network; drivers the service cannot run without are marked `Required()`
- [ ] The key-value store behind revocation (Redis) has persistence on (AOF), `maxmemory-policy
  noeviction`, and only a caught-up replica is promoted. If it is emptied anyway, everyone is signed
  out and the log shows "revocation store has no generation marker"
  ([SECURITY.md](SECURITY.md#revocation-store))
- [ ] Gateway behind a TLS terminator (set `TRUSTED_PROXIES`) or with `PUBLIC_TLS_*`; `ADMIN_PORT` internal
- [ ] auth: `EMAIL_PROVIDER=resend` (+ key, from) and/or `SMS_PROVIDER=webhook` (+ https URL)
- [ ] `CORS_ORIGINS` and `WS_ORIGINS` set to the real app origins
- [ ] The startup log shows no "in-process stand-ins" warning (a production service without a bus driver does not start)
- [ ] Run every service once with `-check-env`

## Rotating keys

| Key | Steps |
|---|---|
| Token signing (`JWT_SIGNING_KEYS`) | Generate (`weft keys`), put the new key first and keep the old one after it; deploy auth. Verifiers on JWKS pick it up by themselves; with `JWT_PUBLIC_KEYS` add the new public key there **before** deploying auth. After the longest access-token lifetime, remove the old key everywhere. |
| File encryption (`DOCUMENT_ENCRYPTION_KEY`) | Put `newid:<hex>` first and keep the old key (with its id, or the bare old key); deploy; call `Reencrypt` for every stored object; remove the old key. |
| One-time codes (`OTP_KEY`) | Replace and deploy: only codes issued in the last 5 minutes stop working. |
| Service certificates | Issue new ones from the same CA and roll out; to change the CA, trust both CAs in `TLS_CA_PATH` during the switch. |

## Outage drills

The fail-closed table in [SECURITY.md](SECURITY.md#fail-closed) is tested, not just written. Each test
runs a real component (the token verifier behind `RequireUser`, the Redis and MongoDB drivers, a service
with its readiness probes, the gateway), then makes its dependency unreachable the way a dead server
does (connections reset, new ones refused), checks the component denies, brings the dependency back and
checks the **same** component, client and connection pool serve again with no restart.

| Failure | What must hold | Test |
|---|---|---|
| Redis down | A valid token is not admitted: `RequireUser` answers 503 and no handler runs; revoking fails loudly; after recovery the markers set before the outage still hold and the failed revocation can be retried | `drivers/redis` `TestOutageRevocationFailsClosedAndRecovers` |
| Redis down | Rate limits and lockouts deny with a retry time; a failure recorded during the outage locks; nothing denied during it is stored | `drivers/redis` `TestOutageRateLimitsDenyAndRecover` |
| Redis down | The gateway answers 429 with `Retry-After` and no request reaches a backend; it serves again by itself | `services/gateway` `TestOutageRateLimitDeniesAtTheGatewayAndRecovers` |
| Redis or MongoDB down | `/readyz` is 503 with the failed check named, `/healthz` stays 200 (a restart would not help), and `/readyz` is 200 again after recovery | `drivers/redis` `TestOutageReadinessGoesRedAndRecovers`, `drivers/mongo` `TestOutageReadinessGoesRedAndRecovers` |
| MongoDB down | Reads and writes fail within the caller's deadline, nothing is acknowledged that was not written, and the same client works again with the earlier data intact | `drivers/mongo` `TestOutageReadinessGoesRedAndRecovers` |
| Redis down | A consumer loses nothing: messages published by other instances during the outage, and one being handled when Redis died, are delivered after it returns (at least once); `Publish` from the cut-off instance returns an error instead of dropping the message | `drivers/redis` `TestOutageBusConsumerResumesWithoutLoss` |
| Redis down | The revocation announcement channel (`account:events`) resubscribes | `drivers/redis` `TestOutagePubSubResubscribes` |
| Token issuer down | Nothing cached: 503, not 401; cached keys keep working, even stale; a token of an unseen key, or a forged one under a known key id, is refused; after a restart with a rotated key set the new key is picked up with no verifier restart | `kit/auth` `TestIssuerOutageFailsClosedAndRecovers` |
| No verified certificate | 401 outside dev (not an outage; listed because it is a row of the table) | `kit/auth` `TestServicesOnlyFailsClosedByDefault`, `TestFromGatewayWithoutCertificates`, `kit/grpcx` `identity_test.go` |

The Redis driver tests run on miniredis everywhere and on a real server as well when `TEST_REDIS_URI` is
set; the gateway test skips without it and the MongoDB test skips without `TEST_MONGO_URI`; the issuer
test needs no server. CI sets both URIs. To run them on your machine against a throwaway Redis and
MongoDB (the Redis database in the URI is flushed):

```
docker run -d --rm -p 6379:6379 redis:7-alpine
docker run -d --rm -p 27017:27017 mongo:7
TEST_REDIS_URI=redis://localhost:6379/15 TEST_MONGO_URI=mongodb://localhost:27017 make outage-test
```

What these tests do not cover: a server that restarts *empty* (flushed, or failed over to an empty
replica), which is the revocation store's generation marker ([SECURITY.md](SECURITY.md#revocation-store)),
and a server that accepts connections but never answers, which `TestRealStalledServerFailsLimitsWithError`
covers for rate limits. A drill against the full compose stack (`docker compose stop redis`, then
`start`, with `scripts/smoke.sh`-style requests in between) is still manual.
