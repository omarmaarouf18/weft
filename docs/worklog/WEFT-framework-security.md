# WEFT-framework-security: safer defaults in the kit, the drivers and CI

Branch `claude/framework-security`, on `dev`. The part that touches `services/auth` is separate
(`docs/worklog/WEFT-auth-limits.md`), because it builds on open pull requests.

## Changed

- `drivers/redis`, `tools/weft dlq`: a `REDIS_URI` that cannot be read is refused without being quoted; with
  Sentinel the user, database and TLS of the URI apply, not only the password.
- `drivers/redis`, `drivers/mongo`: outside dev a connection without TLS stops the service unless
  `REDIS_ALLOW_PLAINTEXT` / `MONGO_ALLOW_PLAINTEXT` is `true`.
- `kit/ratelimit`: a key that is an IPv6 address counts as its /64, in every limiter.
- `drivers/otlp`: spans never carry a query string.
- `kit/redact`, `kit/logx`, `kit/httpx`: signed tokens and `Bearer` credentials are redacted anywhere in log
  lines and security events; `RedactURI` no longer returns a URI whose password landed in the path.
- `kit/service`: `HTTP_WRITE_TIMEOUT` (60 s) disconnects a client that accepts no data,
  `HTTP_MAX_CONNECTIONS` (off) caps open connections; a route under `/internal/` needs a certificate outside
  dev even without `ServicesOnly`.
- `drivers/grpc`: `(*Driver).AllowServices`.
- `go-upgrade.yml`: the change is checksummed before dependency code runs, and
  `scripts/check-upgrade-patch.sh` allows only version and checksum lines in it.
- `images.yml`, `release.yml`: a run started by a person waits for the `release` environment; images carry an
  SBOM. `Dockerfile`: the runtime base is pinned by digest. `tags.json` covers `tools/weft/v*`.

## Decisions

- Refusing plaintext Redis and MongoDB outside dev, with an explicit opt-in, was picked by the project
  coordinator, not yet confirmed by the owner. It follows the rule `drivers/otlp` already has. To warn
  instead, change the two `env.Check` calls in the drivers' `Configure`.
- The IPv6 rule is inside the limiters, so no service has to change its keys. Keys that contain more than the
  address are not touched.
- `http.Server.WriteTimeout` was not used: it would cut long downloads and event streams.
- `AllowServices` is a method, not an option of `grpc.New`: changing the signature of `New` breaks the API check.
- `golang` in the Dockerfile stays pinned by exact version, not by digest: `go-upgrade.sh` would have to look
  the digest up, and a security fix must not wait for that.
- `/internal/` without `ServicesOnly` does not refuse the gateway: a port has such a route on purpose.

## CHANGELOG text (for the owner to fold in)

- **Breaking:** outside dev a service refuses Redis or MongoDB without TLS. Use `rediss://` and `tls=true`, or set
  `REDIS_ALLOW_PLAINTEXT=true` / `MONGO_ALLOW_PLAINTEXT=true`.
- **Upgrade:** with Sentinel, the user, database and TLS of `REDIS_URI` now apply.
- **Upgrade:** an unreadable `REDIS_URI` stops the service at start-up.
- Added `HTTP_WRITE_TIMEOUT`, `HTTP_MAX_CONNECTIONS`, `redact.Tokens` and `(*grpc.Driver).AllowServices`.
- Security: rate limits count IPv6 clients by /64; tokens and query strings stay out of logs and traces.

## Questions for the owner

- Confirm the plaintext rule above (work stopped: no).
- After the merge, run `scripts/apply-rulesets.sh` again (with `WEFT_APP_ID`): the live tag ruleset changes only then.

## Not verified

- The changed workflows have not run on GitHub: the environment rule and the SBOM show on the next publish.
- On HTTP/2 a client can still pause a single stream; the write bound covers the connection.
