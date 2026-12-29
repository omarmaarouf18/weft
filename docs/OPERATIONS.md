# Operations

## Ports

| Port | What |
|---|---|
| `PORT` (8080) | HTTP API, plus `/healthz`; `/readyz` and `/metrics` too, except on the gateway |
| `GRPC_PORT` (9090) | gRPC, only when the service registers gRPC services |
| `ADMIN_PORT` (9100) | gateway only: `/healthz`, `/readyz`, `/metrics`. **No authentication**: keep it internal and restrict who can reach it ([below](#admin_port-and-the-network)) |

### `ADMIN_PORT` and the network

`ADMIN_PORT` is not protected by weft. The gateway keeps `/readyz` and `/metrics` off its public
listener, but anyone who can open a connection to port 9100 can read them: service and route names, error
and request counts, and whether each backend is up. It serves no write operation. Every other service
serves `/readyz` and `/metrics` on its own `PORT`, which is mutual TLS outside dev, so only the gateway
has this exposure.

Do not publish the port outside the cluster (no Service of type LoadBalancer or NodePort and no ingress
route for it; in compose, no `ports:` entry for 9100) and admit only your monitoring system. A Kubernetes
`NetworkPolicy` for the gateway pods, to adapt to your labels and your monitoring namespace (it is an
example, not a tested manifest; reference manifests are tracked in #48):

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: gateway-admin-port
spec:
  podSelector:
    matchLabels: { app: gateway }          # your gateway pods
  policyTypes: [Ingress]
  ingress:
    - ports: [{ port: 8080 }]              # PORT: the public listener, from the ingress/load balancer
    - from:
        - namespaceSelector:
            matchLabels: { kubernetes.io/metadata.name: monitoring }   # where Prometheus runs
      ports: [{ port: 9100 }]              # ADMIN_PORT: monitoring only
```

Check that your readiness and liveness probes still pass after you apply it: whether the kubelet's own
traffic is subject to policy depends on your network plugin.

## gRPC is a driver

gRPC and protobuf (about 11.6 MiB of binary) are linked only into a service that uses `drivers/grpc`;
`kit/service` does not import them. There is no build tag to remember. See [drivers.md](drivers.md#driversgrpc).

## Probes

- Liveness: `GET /healthz` (or `/app -healthcheck` inside the container).
- Readiness: `GET /readyz` runs every driver's check (connection ping) with a 2 s bound each. During shutdown it fails
  first, then `DRAIN_DELAY` (5 s) passes, then listeners stop and in-flight requests finish, then
  bus consumers stop and running bus handlers finish, all within `SHUTDOWN_TIMEOUT` (20 s, drain delay
  included). A handler still running at that point is cancelled and its message redelivered to another
  instance. Give the container a few seconds more than `SHUTDOWN_TIMEOUT` before it is killed.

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
| `bus_consumer_pending` (gauge) | service, topic, group |
| `bus_consumer_lag` (gauge) | service, topic, group |
| `bus_stream_length` (gauge) | service, topic |
| `bus_dead_letters` (gauge) | service, topic |

Alert on a rising `outcome="retry"` or any `outcome="dead_letter"`: a consumer is failing.

The four bus gauges come from the Redis driver, which reads them every 15 seconds for each topic and
group the service subscribes to:

- `bus_consumer_pending`: messages delivered to the group and not yet acknowledged (in a handler,
  waiting for a retry, or left by a stopped instance until another claims them). It should stay
  within a few times the handler concurrency; steady growth means handlers fail or hang.
- `bus_consumer_lag`: messages in the stream not yet delivered to the group. Alert when it keeps
  growing, and well before it nears the stream cap (see below). `-1` means Redis cannot count it:
  the server is older than Redis 7, or entries the group had not read were trimmed or deleted,
  which on Redis 7 means the group lost messages. Alert on `-1` there.
- `bus_stream_length`: entries in `bus:<topic>`, at most about the cap.
- `bus_dead_letters`: entries in `bus:<topic>:dlq`. Any increase needs a look (below).

### Consumers

Every running instance is one consumer in its Redis consumer group, named `<host>-<pid>-<random>`. It
removes itself when it stops; the consumers of crashed instances are removed by running ones after
an hour, so `XINFO CONSUMERS bus:<topic> <group>` lists about as many as there are instances. A consumer
that still has pending messages is never removed: another instance claims those first. If the Redis
user is limited by ACL, allow `XINFO CONSUMERS` and `XGROUP DELCONSUMER`.

### Bus retention

Each topic stream and each dead-letter stream is capped at about `MaxLen` entries, 100000 unless
the service sets `redis.BusMaxLen(n)` on the driver. Redis trims whole internal nodes, so a stream
can hold somewhat more than the cap, never fewer. Trimming drops the oldest entries **whether or not
every group has read them**: a group that falls more than the cap behind (a consumer down for long
under load) loses those messages, and the oldest dead letters go once the dead-letter stream is
full. Size the cap for the longest outage you want to ride out (messages per second times seconds)
and watch `bus_consumer_lag`. Nothing else expires: there is no time-based retention.

### Dead letters

A dead letter is a message that failed `MaxDeliveries` times or that a handler rejected with
`bus.Permanent`. Read them with the `weft` command, using the same `REDIS_URI` (or Sentinel
variables) as the services:

```sh
weft dlq list orders.created                  # oldest first: id, original id, group, attempt, reason, payload
weft dlq list orders.created --group billing --limit 20
weft dlq replay orders.created --id 1765...-0 # one or more ids (repeat --id, or comma-separated)
weft dlq replay orders.created --all --group billing
```

Fix the cause first (deploy the handler fix, or correct the data), then replay. A replay publishes
the message to the topic again as a new entry with its original payload, key, headers and publish
time, and removes it from the dead letters in the same transaction. **It reaches every group of the
topic**, not only the one that failed, so the other consumers see it a second time; that is safe
because bus handlers must be idempotent (delivery is at least once). `--prefix` matches a driver
`Prefix` other than `bus:`, and `--maxlen` the cap the services use (default 100000). To drop a dead
letter without replaying it, delete it with `redis-cli XDEL bus:<topic>:dlq <id>`.

## Traces

Add the `otlp` driver and set `OTEL_EXPORTER_OTLP_ENDPOINT`: spans of HTTP, gRPC and service calls go
to the collector, linked across services by the propagated trace context. A bus message carries that
context too, so what its handler calls belongs to the publisher's trace; the message itself has no span.

Spans are sent in the background. A collector that is down or hangs does not slow or fail requests: up to
2048 spans wait, the rest are dropped, and the service logs `otlp: exporting traces failed` at most once a
minute. Shutdown tries to send what is left within `SHUTDOWN_TIMEOUT`. `drivers/otlp`
`TestCollectorOutageDoesNotSlowRequests` checks this; `make otlp-test` checks that spans reach a real collector.

Without the driver a service creates no spans and does not propagate trace context (request ids still flow), so add
it to every service on a path you want to trace.

## Logs

JSON on stdout in production (text in dev), one line per event, tagged with `service`; request ids in
`X-Request-ID` link a request across services. Security events have `msg=security_event`.

### Security event log fields

`httpx.Auditor` writes every security event as one JSON line with the fields below (the `event_type`
values `auth` emits are listed in [SECURITY.md](SECURITY.md#data-handling)). These keys and
`msg="security_event"` are frozen under the v1 compatibility policy, like the metrics above
([COMPATIBILITY.md](COMPATIBILITY.md#28-metric-names-and-log-fields)).

| Field | Meaning |
|---|---|
| `time` | log record timestamp written by `slog` |
| `level` | log level written by `slog` (`INFO`) |
| `msg` | fixed event marker (`security_event`) |
| `timestamp` | event time in UTC, RFC 3339 |
| `event_type` | kind of security event (for example `login_success`) |
| `service` | service name that emitted the event |
| `actor_id` | acting user or caller id (empty when unknown; tokens redacted) |
| `tenant_id` | tenant id (empty when absent; tokens redacted) |
| `detail` | extra context such as channel or outcome (tokens redacted) |
| `client_ip` | client address when the event came from a request |

## Production checklist

- [ ] `APP_ENV=production` (or anything but local/test)
- [ ] Internal CA, and per-service cert + key (`TLS_CERT_PATH`, `TLS_KEY_PATH`, `TLS_CA_PATH`) whose
  first DNS SAN is the service name; the gateway's matches `GATEWAY_IDENTITY`
- [ ] Service certificates are short-lived and renewed before they expire: weft does not read
  revocation lists, so a leaked certificate is trusted until it expires
- [ ] auth: `JWT_SIGNING_KEYS` (`weft keys`) and `OTP_KEY` (`weft secret`), mounted as files
  (`*_FILE`); every other service: `JWT_JWKS_URL` (https) or `JWT_PUBLIC_KEYS`
- [ ] Internal routes allow only the services that need them (`s.ServicesOnly("billing")`; for auth and
      notification, `INTERNAL_CALLERS`)
- [ ] Every datastore and broker behind a driver uses authentication and is reachable only from the
  internal network; Redis and MongoDB over TLS (`rediss://`, `tls=true`), or `REDIS_ALLOW_PLAINTEXT=true` /
  `MONGO_ALLOW_PLAINTEXT=true` as a decision about a network you trust; drivers the service cannot run without are marked `Required()`
- [ ] The key-value store behind revocation (Redis) has persistence on (AOF), `maxmemory-policy
  noeviction`, and only a caught-up replica is promoted. If it is emptied anyway, everyone is signed
  out and the log shows "revocation store has no generation marker"
  ([SECURITY.md](SECURITY.md#revocation-store); state and backups: [STATE.md](STATE.md))
- [ ] Gateway behind a TLS terminator (set `TRUSTED_PROXIES`) or with `PUBLIC_TLS_*`; `ADMIN_PORT` internal
  and reachable only from monitoring: it has no authentication ([above](#admin_port-and-the-network))
- [ ] The gateway's rate limit is per client address only: if users share addresses, raise
  `RATE_LIMIT_PER_MIN`, and put per-route or per-user limits at the edge or in the service
  ([gateway.md, G8](gateway.md))
- [ ] `HTTP_MAX_CONNECTIONS` on the gateway fits its memory and file limits, or the edge proxy caps connections
- [ ] Redis is monitored for evictions and the persistence and eviction settings are checked
  ([below](#checking-the-revocation-store))
- [ ] auth: `EMAIL_PROVIDER=resend` (+ key, from) and/or `SMS_PROVIDER=webhook` (+ https URL)
- [ ] `CORS_ORIGINS` and `WS_ORIGINS` set to the real app origins
- [ ] The startup log shows no "in-process stand-ins" warning (a production service without a bus driver does not start)
- [ ] Run every service once with `-check-env`

## Checking the revocation store

weft detects a revocation store that lost *everything* (the generation marker). It cannot detect one that
lost *some* markers while the generation marker survived: Redis evicting keys under memory pressure, or a
replica that had not caught up being promoted. Redis reports neither as an error, so check and alert on
it yourself:

| Check | How | Must be |
|---|---|---|
| Eviction policy | `redis-cli CONFIG GET maxmemory-policy` (managed Redis often blocks `CONFIG`: read it from the provider's settings) | `noeviction` |
| Persistence | `redis-cli INFO persistence` | `aof_enabled:1` |
| Evictions | `redis-cli INFO stats`, field `evicted_keys` (redis_exporter: `redis_evicted_keys_total`). Alert on any increase | stays `0` |
| Failover | promote a replica only when its replication offset has caught up with the primary's | |

With `noeviction`, a full Redis refuses writes instead of dropping keys; weft then fails closed (503), which
you will see in the readiness probe and the error rate. If `evicted_keys` is above zero, or a replica that
was behind was promoted, assume some revoked tokens are valid again. To sign everyone out and close that
gap at once, delete the generation marker: `redis-cli DEL jwt:store_generation`. Every access and refresh token
issued before that second is refused ([SECURITY.md](SECURITY.md#revocation-store)). An auth build without
WEFT-refresh-generation still exchanges old refresh tokens for new access tokens: there, delete the refresh records
too, as [STATE.md](STATE.md#restoring-a-redis-backup-older-than-the-current-mongodb-state) shows. A service that is not
built on weft follows the marker only if its own code reads it; until then it keeps accepting its old tokens. Otherwise
the worst case is a revoked token valid until it expires (`ACCESS_TTL`, 15 minutes by default).

## Rotating keys

Each step is a configuration change rolled out to every instance of the services it names. **Finish a
step on every instance before starting the next**: an instance still on the previous step must accept
what the new one produces. Each runbook is a test that follows these steps with instances rolled one
at a time (named below). See [STATE.md](STATE.md#secrets-and-keys-that-are-state) for which keys
and stores require backups.

| Key | Steps |
|---|---|
| Token signing (`JWT_SIGNING_KEYS`) | 1. Generate a key (`weft keys`). Add it **second** in auth's `JWT_SIGNING_KEYS` (the old key still signs) and add its public key to every `JWT_PUBLIC_KEYS`; JWKS verifiers need nothing. 2. Move the new key **first** in auth. 3. After the longest access-token lifetime (`ACCESS_TTL`, 15 minutes by default) has passed since step 2, remove the old key from `JWT_SIGNING_KEYS` and `JWT_PUBLIC_KEYS`. |
| File encryption (`DOCUMENT_ENCRYPTION_KEY`) | Starting from a keyring `k1:<hex>`: 1. Add `k2:<hex>` **second** (k1 still encrypts). 2. Move k2 **first**. 3. Call `Reencrypt` for every stored object (storage has no listing: go through the keys your application recorded). 4. Remove k1. Moving from one key without an id to a keyring cannot be rolled: every keyring writes a format that an instance on the bare key cannot read, so switch all instances at once (stop them, or run one) with `k2:<hex>,<old hex>`, then continue at step 3. |
| One-time codes (`OTP_KEY`) | Replace and deploy. Codes pending at the switch (issued within `OTP_TTL`, 5 minutes by default), and during the rollout codes requested from one version and entered at the other, are refused as invalid; the person requests a new code. Access tokens stay valid, but refresh tokens issued before the switch are refused (the key also signs refresh tokens and their stored records), so everyone signs in again when their access token expires. |
| Service certificates | Replace the files in place: a running service uses them for new connections within a few seconds, without a restart ([below](#certificate-files-are-reloaded)). Renewing under the same CA: issue new certificates and put them in place; old and new mix freely. Changing the CA: 1. put both CAs in every `TLS_CA_PATH`; 2. issue certificates from the new CA and put them in place; 3. once no certificate of the old CA is in use, remove it from `TLS_CA_PATH`. |

What the tests showed about each:

- **Token signing.** A single step that puts the new key first breaks the rollout: an auth instance not
  yet rolled, and any verifier whose `JWT_PUBLIC_KEYS` lacks the new key, refuse every token the rolled
  instance signs. Removing the old key before the access-token lifetime refuses tokens that are still
  valid. A JWKS verifier caches the key set for 10 minutes, so it accepts a removed key for up to 10
  minutes after auth stops publishing it (longer while auth is unreachable or takes more than 250 ms to
  answer: cached keys stay in use until a refresh succeeds): after a key leak, restart the JWKS
  verifiers as well.
  `kit/auth/jwt` `TestRunbookTokenSigningKeys`.
- **File encryption.** Putting the new key first in one step leaves instances still on the old keyring
  unable to read the files the rolled ones write. Removing the old key before every object is
  re-encrypted makes the rest unreadable (refused with the missing key id, never returned as garbage).
  `kit/storage` `TestRunbookFileEncryptionKeys`, `TestRunbookFileEncryptionFromASingleKey`.
- **One-time codes.** `services/auth` `TestRunbookOTPKey`.
- **Service certificates.** Certificates of the new CA before every service trusts it fail in both
  directions; a certificate of the removed CA is refused as client and as server.
  `kit/tlsx` `TestRunbookServiceCertificates`; the same steps on running services, `TestReloadWithoutRestart`.

### Certificate files are reloaded

A service looks at `TLS_CERT_PATH`, `TLS_KEY_PATH`, `TLS_CA_PATH` (and `PUBLIC_TLS_CERT_PATH`,
`PUBLIC_TLS_KEY_PATH`) when it makes or accepts a connection, at most every 5 seconds, and uses changed
files from then on: HTTP and gRPC, as server and as client. The paths stay the same; changing a path
or another variable still takes a restart.

- **Success** is the log line `tls files reloaded`, with the new expiry date. Wait for it on every
  instance before you start the next step of a CA change. It is written at the next connection, which
  the readiness probe makes soon enough.
- **Failure keeps the old files.** A missing or half-written file, a certificate that does not match its
  key, or one that is expired or not yet valid changes nothing; the service logs one warning,
  `tls files changed but cannot be used`, and tries again. Alert on it: the old certificate still expires.
  Copying the three files one after the other is therefore safe.
- **Open connections are not cut.** A connection keeps the certificate and the trust it started with.
  HTTP clients drop their idle connections after a change, but a busy connection, a WebSocket or a gRPC
  connection stays until it closes. To end them at once, after a theft for example, restart. A resumed TLS
  session is checked against the current CA, so it does not outlive a removed one.
- **Your own servers and clients.** `s.Client`, `s.HTTPClient` and `drivers/grpc` reload. If you use
  `s.ClientTLS` or `s.ServerTLS` directly, wrap it: `tlsx.Transport(t, s.ClientTLS)` for an
  `http.Transport`, `tlsx.Listening(s.ServerTLS, "h2", "http/1.1")` for a listener, `tlsx.Current(...)` for
  one connection. Otherwise that client or listener keeps the files it started with.

Tests: `kit/tlsx` `TestReload...`, `kit/service` and `drivers/grpc/grpcx` `TestCertificatesReloadWithoutRestart`.

## A stolen certificate or CA key

weft trusts a certificate until it expires: it reads no revocation list (CRL or OCSP). So there is no
"revoke this one certificate" switch. What to do depends on what was stolen. In both cases the CA
replacement is the tested runbook
([Service certificates](#rotating-keys), `kit/tlsx` `TestRunbookServiceCertificates`).

**Prevent it: short lifetimes.** Issue service certificates that live for days, not years (as short as
your renewal automation allows; avoid more than 90 days) and renew them in place under the same CA.
A stolen certificate is then useful to a thief only until it expires, and a stolen file without its private
key is useless.

**One service's certificate and key were stolen.** The thief can act as that service, and only as that
service: internal routes name the services allowed to call them, so the damage is limited to the routes
that name it (and to routes that name no one, which admit any service of the CA).
1. Contain first: find how the key left and close it; restrict who can reach the services at the network
   (a network policy or firewall) so the thief needs a foothold inside it.
2. Replace that service's certificate with a new one from the same CA so the service
   itself is on a key the thief does not have.
3. The stolen certificate still works until it expires. To cut it off before that, replace the CA:
   issue every certificate from a new CA and remove the old one, as below. That is the only complete
   cut-off weft offers; a partial one is to give the service a new name and change the services named in
   `ServicesOnly(...)` (and `GATEWAY_IDENTITY`, for the gateway), which does not help routes that name no
   one. That variant has no test.

**The CA's private key was stolen.** The thief can mint a certificate for any service, including the
gateway: treat every service as possibly impersonated.
1. Create a new CA on a machine the thief never touched, and a new key that stays off the service hosts.
2. Run the "changing the CA" steps from [Rotating keys](#rotating-keys), and do not stop in the middle:
   while both CAs are in `TLS_CA_PATH` the thief's certificates are still accepted, so go from step 1 to
   step 3 in one maintenance window. Then restart every service: a connection the thief already has open
   survives the reload.
3. A forged auth certificate could have served a forged key set to services that fetch keys from `JWT_JWKS_URL`.
   Restart those services after the CA change (they cache the key set for 10 minutes) and rotate
   `JWT_SIGNING_KEYS` as described there, so a token signed with a key the thief supplied stops working.
4. Review the logs and the audit events from before you noticed for calls to internal routes you
   do not recognise, and decide whether anything the thief could reach (internal routes, the key set)
   needs a further response.

If you cannot restart everything quickly, shutting down the services and starting them again on the new
CA only is simpler and faster than the overlap, at the price of an outage.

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
| No verified certificate | 401 outside dev (not an outage; listed because it is a row of the table) | `kit/auth` `TestServicesOnlyFailsClosedByDefault`, `TestFromGatewayWithoutCertificates`, `drivers/grpc/grpcx` `identity_test.go` |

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
replica), which is the revocation store's generation marker ([SECURITY.md](SECURITY.md#revocation-store),
[STATE.md](STATE.md#what-happens-if-redis-is-lost)),
and a server that accepts connections but never answers, which `TestRealStalledServerFailsLimitsWithError`
covers for rate limits. A drill against the full compose stack (`docker compose stop redis`, then
`start`, with `scripts/smoke.sh`-style requests in between) is still manual.
