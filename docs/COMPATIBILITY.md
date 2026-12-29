# Compatibility policy (v1)

**The promise:** a project that builds and runs on weft `v1.N` keeps building and running, with the
same configuration, the same data and the same clients, on every later `v1.x`. Upgrading inside v1 is
`go get` plus a rebuild, never a migration. Anything that breaks that needs `v2`.

This page is the rulebook that promise is judged against. Every issue and pull request that touches
a covered surface (section 2) is checked against it. The reasoning behind it is in
[ADR 0008](adr/0008-v1-compatibility-policy.md).

Words used here: **MUST**, **MUST NOT** and **MAY** are rules for weft's maintainers. A *breaking*
change is one that can make a correct, existing consumer fail to build, fail to start, behave
differently, or lose data after upgrading. A *consumer* is a project that imports the kit or a
driver, runs a ready service, or talks to one.

## 1. Versions and modules

- Releases use [semantic versioning](https://semver.org): `v1.MINOR.PATCH`.
  - **Patch** (`v1.2.3` to `v1.2.4`): bug fixes and security fixes. Nothing new is promised or removed.
  - **Minor** (`v1.2.x` to `v1.3.0`): backward-compatible additions and deprecations.
  - **Major** (`v2.0.0`): the only release that may break anything in section 2. A Go major is a new
    module path (`.../kit/v2`), so v1 and v2 can coexist in one build while a project migrates.
- The library modules, `kit` and `drivers/{redis,mongo,otlp,grpc}`, are what consumers import and what
  semver covers. They share one version number (`kit/vX.Y.Z`, `drivers/<name>/vX.Y.Z`; AGENTS.md rule
  15). The ready services and the images built from them (`ghcr.io/omarmaarouf18/weft-<service>:X.Y.Z`)
  use the same number. How the tags are cut for a multi-module repository (tag names, lockstep
  releases, what a driver requires of the kit) is in
  [Module versions](WORKFLOW.md#module-versions).
- `examples/`, `ports/` and `tools/weft`'s templates are reference code, not modules consumers
  import. They are not versioned for compatibility (section 3). What is not part of 1.0 at all
  (more drivers, protobuf code generation, a Flutter package) is listed in
  [After 1.0](ARCHITECTURE.md#after-10).
- **Before v1.0.0** (`v0.x` only) a minor release MAY break an exported API with a CHANGELOG entry
  under "Breaking".
- **From `v1.0.0-rc.1`** the surface in section 2 only gets fixes; a break needs the owner's decision
  and a new release candidate (the release-candidate process is #30). From `v1.0.0` this page applies
  in full.

## 2. What is covered

Each part below says what is covered, what is breaking (a change that needs v2), what is not breaking
(allowed in a minor or patch), and how a covered item is deprecated. The general deprecation process
is section 5; the entries here only say where the notice goes.

Two rules apply to every part:

- **Documented behaviour is part of the surface.** A change that makes a doc comment, a page under
  `docs/`, or a service's `main.go` header untrue is breaking unless the documentation was wrong
  (section 4).
- **Tightening is breaking.** Rejecting input that was accepted, shrinking a limit, or requiring
  something that was optional breaks consumers exactly as removing a field does.

### 2.1 Go API of `kit` and the drivers

**Covered:** every exported identifier of every package of `kit` and of `drivers/redis`,
`drivers/mongo`, `drivers/otlp` and `drivers/grpc`: functions, types, methods, fields, constants, variables, struct
tags that define a wire format, and the documented behaviour of each, including the conformance
suites (`bustest`, `kvtest`, `pubsubtest`, `ratelimittest`). Types from other modules that appear in
our signatures or struct fields (for example the `RegisteredClaims` embedded in `jwt.Claims`, or the
native client a driver exposes) are part of our surface: we do not move them to a new major version
of that module inside v1.

**Breaking:**
- Removing or renaming an exported identifier, or moving it to another package.
- Changing a signature: a parameter, a result, a type parameter, a receiver, an option's type.
- Adding a method to an exported interface, because every implementation outside the repository stops
  compiling. This applies to `service.Driver` and the capability interfaces (`bus.Bus`, `kv.Store`,
  `pubsub.PubSub`, `ratelimit.Store`) that drivers implement. They remain unchanged throughout v1.x;
  see [How capabilities grow](drivers.md#how-capabilities-grow) and [ADR 0009](adr/0009-extensible-driver-contracts.md).
- Removing a field from an exported struct, changing its type, or adding a field that makes a
  comparable struct non-comparable.
- Changing documented behaviour: a different error, a different default, a different order of
  effects, a new panic, a new requirement on the caller, or a change to what an `Option` does.
- Raising the major version of a dependency whose types are in our API, as described above.

**Not breaking:**
- Adding a package, function, type, method on a struct, constant, or struct field.
- Adding a new `Option` or a new optional method discovered by type assertion.
- Making a function accept more input, or return a more specific error that still satisfies the
  `errors.Is` / `errors.As` checks the docs promise.
- Performance changes, and fixing a bug where the code contradicted its documentation (section 4).

Consumers MUST build struct values with keyed fields and MUST NOT depend on the exact set of fields
of a struct we did not document as fixed. Unkeyed struct literals are not protected.

**Deprecate:** add a paragraph that starts with `Deprecated:` to the identifier's doc comment. It
names the replacement and the release that introduced the deprecation. The old identifier keeps
working and keeps its tests. (A deprecation with no replacement is allowed only for something unsafe
to use; section 5 says what the notice then contains.)

### 2.2 Environment variables

**Covered:** the name, meaning, accepted values, and default of every variable listed in
[configuration.md](configuration.md), in the `main.go` header of a ready service, or in a doc
comment of the kit or a driver that reads it, plus the `NAME_FILE` convention and the rule that
`APP_ENV` other than `local` or `test` is production.

**Breaking:**
- Removing or renaming a variable, or changing what it means.
- Changing a default, or the value that selects a mode (for example `EMAIL_PROVIDER`).
- Making an optional variable required, or rejecting a value that was valid.
- A new required variable outside dev. A service that starts today MUST still start tomorrow with
  the same environment.

**Not breaking:**
- A new optional variable whose default keeps today's behaviour.
- Accepting more values for an existing variable.
- Changing a default in dev (`APP_ENV=local|test`) only, since dev behaviour is not covered
  (section 3).

**Deprecate:** keep reading the old name, log a one-line warning at start-up naming the replacement
(without printing the value), and list it in `docs/configuration.md` as deprecated. When both the old
and the new name are set, the new name wins and the start-up message says so.

### 2.3 HTTP API of the ready services

**Covered:** for `services/gateway`, `services/auth` and `services/notification`: paths, methods,
the request and response bodies (field names, types, meaning), status codes for each documented
condition, the authentication each route requires (Bearer token, certificate identity,
`/internal/` routes), the error body shape (`error`, `code`, `request_id`) and the `code` values,
documented headers, query parameters, the WebSocket protocol of `/notifications/ws`, and the
gateway's behaviour: route matching, `API_PREFIX`, header stripping, blocking `/internal/`, CORS and
rate-limit responses. `/internal/` routes are covered for the services allowed to call them. The contracts are
`services/auth/openapi.yaml`, [notification-api.md](notification-api.md) with `services/notification/openapi.yaml`, and
[gateway.md](gateway.md); tests run every route, status code, frame and guarantee they list.

Also covered, because deployments are built around them:
- **Service identity** (ADR 0007): a service is identified by the first DNS SAN, else the CN, of its
  verified client certificate; the gateway's certificate MUST match `GATEWAY_IDENTITY` (default
  `gateway`); `s.ServicesOnly` and `BehindGateway` decide by that name. Changing the rule, or
  accepting fewer certificates than today, breaks every deployment's certificates.
- **Ports and probes:** the meaning of `PORT`, `GRPC_PORT` and `ADMIN_PORT`, which listener serves
  `/healthz`, `/readyz` and `/metrics`, and what each probe answers and when (OPERATIONS.md).
  Moving a probe to another port, or changing when `/readyz` fails during shutdown, breaks
  orchestrator configuration.

**Breaking:**
- Removing a route, field, query parameter, or header, or renaming one.
- Changing a field's type or meaning, or making an optional request field required.
- Changing the status code or `code` for a documented condition.
- Requiring a stronger credential on a route, or accepting weaker input handling.
- Rejecting a request that was valid.

**Not breaking:**
- Adding a route, an optional request field, a response field, a response header, or a new `code` for
  a condition that previously had none. Clients MUST ignore response fields they do not know.
- Changing the human-readable `error` message. Clients MUST NOT parse it; they branch on the status
  and `code`.
- Raising a limit.

**Deprecate:** mark the route or field `Deprecated` in the `main.go` header and in the docs, and send
a `Deprecation` response header on a deprecated route (RFC 9745 style) so a client can notice it.

### 2.4 Event topics and payloads

**Covered:** the topics weft services publish and consume (`users.created`, `notifications.send`
today, and every topic added to the docs later), their JSON payloads (field names, types, meaning),
the message envelope (`bus.Message`: id, topic, business key, headers, attempt) and the headers weft
sets (trace context), and the delivery semantics the docs state: at-least-once, one delivery per
consumer group, retries, and the dead-letter stream. The `account:events` pub/sub channel that
revokes live WebSockets is covered the same way. [events.md](events.md) lists every topic, channel
and payload and is the contract; tests decode a committed fixture of each.

**Breaking:**
- Renaming a topic or removing one a consumer relies on.
- Removing, renaming, or changing the type or meaning of a payload field.
- Reusing a topic with a changed meaning.
- Weakening the delivery guarantee (for example from at-least-once to at-most-once).

**Not breaking:**
- A new topic, a new optional payload field, a new message header.
- Consumers MUST ignore payload fields and headers they do not know.

**Deprecate:** keep publishing the old topic or field next to the new one for at least one minor
release, document the pair in the service's `main.go` header, and mention it in the CHANGELOG under
"Deprecated".

### 2.5 Token claims and key formats

**Covered:** the access-token claims (`user_id`, `role`, `tenant_id`, `email`, `amr`, `sid`, `client`,
and the registered claims `iss`, `exp`, `iat`, `nbf`, `jti`, as the `jwt.Claims` doc comment and
[SECURITY.md](SECURITY.md) describe them), their meaning, the JOSE header (`alg`, `kid`), the
algorithm pinned per key set, the JWKS document served by `auth`, and the textual key formats
(`kid:base64(...)` in `JWT_SIGNING_KEYS` and `JWT_PUBLIC_KEYS`). Refresh-token and one-time-code
semantics (rotation, reuse detection, lockouts) are covered as behaviour.

**Breaking:**
- Removing a claim, changing its type or meaning, or changing which values `role` or `amr` take for
  an existing flow.
- Changing the signing algorithm of an existing configuration, or accepting a token another version
  rejects for a reason the docs state (for example, accepting a wrong `alg`).
- Making a verifier reject tokens an older issuer in the same major line still signs.
- Changing the JWKS or key string format so that older verifiers cannot read it.

**Not breaking:**
- Adding an optional claim. Verifiers MUST ignore claims they do not know.
- Adding support for another algorithm, selected only by new configuration.
- Changing a token's lifetime within the documented range.

**Deprecate:** a claim is deprecated by continuing to issue it while the docs name its replacement;
it is dropped only in the next major version.

> **Decided (#12, [ADR 0010](adr/0010-remove-legacy-auth-modes.md)).** The legacy modes
> (`JWT_ALGORITHM=HS256` with `JWT_SECRET`, and the shared `X-Gateway-Secret` and `X-Internal-Token`
> headers with `GATEWAY_SECRET` and `INTERNAL_SERVICE_TOKEN`) are removed before `v1.0.0`, with no
> deprecation period. They are not part of the v1 surface. Setting one of those variables stops a
> service at start-up with a message naming its replacement.

### 2.6 Redis key layouts and other persisted data

**Covered:** what weft writes to a datastore and expects to find there again after an upgrade.
Today:
- Redis Streams for the bus: `bus:<topic>` and the dead-letter stream `bus:<topic>:dlq` (the
  `Prefix` option changes the leading `bus:`), the consumer group named after the service, and the
  stream entry fields the driver writes.
- Redis keys of the rate-limit store, `ratelimit:count:<key>` and `ratelimit:lockout:<key>`, and the
  values and lifetimes the key-value store holds for revocation markers and one-time codes.
- The revocation store generation marker `jwt:store_generation` (a unix second, no lifetime): a
  token issued at or before it, access or refresh, is rejected, and a missing marker starts a new
  generation.
- Pub/sub channel names and payloads that cross instances, for example the revocation messages
  `{"action":"SESSION_REVOKED","sid":...}` and `{"action":"ACCOUNT_SUSPENDED","user_id":...}`.
- The MongoDB collections and document fields the ready services write (`users` of `auth`,
  `notifications` of `notification`). In `users`, `created_event_due` is present only while the user's
  `users.created` event is still to be published.

**Breaking:**
- Renaming or re-encoding a key, stream, channel, collection, or field so that data written by an
  earlier v1 release is not found or not understood.
- Changing a value's encoding so that an older v1 instance running next to a newer one misreads it
  (section 6).
- Changing a lifetime so that a marker (for example a revocation) expires earlier than it did.

**Not breaking:**
- Adding a new key family, a new field with a safe default, or a new index.
- Adding a field to a stream entry that older readers ignore.

**Reading old data is mandatory; writing new data is two steps.** Every v1 release MUST read
everything any earlier v1 release wrote. A new representation is introduced by first releasing a
version that reads both, and only in a later minor release does anything start writing the new one.
That is what lets an operator roll back one release and run two versions side by side.

**Golden tests hold this rule.** Each persisted or wire format has a fixture committed from v1.0 and a
test that reads it, so a change that v1.x may not make fails a test instead of reaching a deployment:
- access token, key set and the revocation keys: `kit/auth/jwt/golden_test.go`, `kit/auth/jwt/testdata/`;
- encrypted files, both versions, and the keyring: `kit/storage/golden_test.go`, `kit/storage/testdata/`;
- Redis keys and stream fields of the bus, the key-value store and the rate-limit store, and entries
  laid out as v1.0 wrote them: `drivers/redis/golden_test.go`, `drivers/redis/testdata/`;
- the auth service's pending-code and refresh-token records, their key names and hashes, and the user
  document: `services/auth/golden_test.go`, `services/auth/testdata/`.

A fixture is never edited to make a test pass. Regenerating one (`-update`, named in each test file) is a
breaking change and needs the owner's decision (section 4).

**Deprecate:** keep reading the old layout, stop writing it only after the step above, and document
the cleanup an operator may run. Never delete user data in an upgrade.

### 2.7 File formats

**Covered:** the bytes `kit/storage` writes (the leading format version byte, the nonce and
ciphertext layout, and the key ids in the keyring), the `DOCUMENT_ENCRYPTION_KEY` keyring syntax,
the PEM or file contents weft reads for TLS and keys, and any file a weft command prints for later
use (`weft keys` output).

**Breaking:**
- A release that cannot read a file an earlier v1 release wrote.
- Changing a keyring or key string so that the old string is no longer accepted.

**Not breaking:**
- A new format version that older files do not need and that is only written after the two-step
  rule of 2.6.
- A new keyring option.

**Deprecate:** the old format stays readable for the whole of v1, and `Reencrypt`-style helpers
migrate files in place on demand.

### 2.8 Metric names and log fields

**Covered:** the Prometheus metric names, types and label names in [OPERATIONS.md](OPERATIONS.md)
(`http_requests_total`, `bus_handled_total` and the rest), the label values documented there (for
example `outcome` of `bus_handled_total`), and the documented JSON log fields: `service`, the
request id, and `msg=security_event` with its documented fields. The exact list is the tables in OPERATIONS.md; tests compare them with
the code in both directions (#22).

**Breaking:**
- Renaming or removing a metric, a label, or a documented label value, or changing a metric's type
  or unit.
- Renaming or removing a documented log field, or changing `msg=security_event` or its fields.

**Not breaking:**
- A new metric, a new label on a metric that dashboards and alerts select by the existing labels, a
  new log field, a new `security_event` kind.
- Changing the free-text part of a log message, or the order of fields.

**Deprecate:** emit the old and the new metric side by side for at least one minor release and note
the pair in OPERATIONS.md.

### 2.9 The `weft` command line

**Covered:** the commands of `tools/weft` (`new service`, `keys`, `secret`, `version`, `dlq list`,
`dlq replay`) and their flags, the `-check-env` and `-healthcheck` flags of every service, and their
exit codes and machine-readable output. The text that `weft dlq list` prints is for people and may
change.

**Breaking:** removing or renaming a command or flag; changing an exit code or a documented output
format. **Not breaking:** a new command or flag, and the content of the code that `weft new` generates
(section 3). **Deprecate:** keep the old spelling working and print a one-line warning on stderr.

## 3. What is not covered

These MAY change in any release. A change to one of them still gets a CHANGELOG entry when a user
would notice it.

- Anything unexported, anything in a package whose path contains `internal`, test files, and
  fixtures.
- Identifiers and packages whose doc comment starts with `Experimental:`. Using one is opting out of
  the promise; promoting it to stable is a minor release. Two limits keep this from becoming an
  escape hatch: an `Experimental:` identifier MUST NOT appear in the signature or fields of a stable
  one, and each is listed in the CHANGELOG when it is added. (Whether the marker is a doc comment or
  an `x/` import path is for the owner to decide.) Today the experimental packages are `kit/storage`
  (its Go API only; the file format it writes is covered by section 2.7), `kit/redact`,
  `kit/passwordpolicy` and `kit/resilience`.
- `examples/`, `ports/`, `deploy/` (the compose stack is a development aid), and the files `weft new`
  generates. Generated code is yours once generated; how it follows kit changes is #54.
- Behaviour that exists only when `APP_ENV=local|test`: in-memory stand-ins for missing drivers,
  printed one-time codes, relaxed TLS and secret checks. The in-memory implementations' *contract*
  (the conformance suites) is covered; their performance and their dev-only fallbacks are not.
- The text of human-readable messages: error messages, log messages, and the `error` field of an
  error body (the `code` is covered).
- Timing, ordering and performance that the docs do not state, and resource use.
- The order of fields in JSON output, and whitespace.
- Container images beyond their tag and entry point: the base image, operating-system packages, and
  the `latest` tag, which moves. A versioned tag is immutable.
- Transitive dependencies. We MAY update them, including to a new major version, as long as no type of
  theirs is in our API (section 2.1).
- Pre-release versions (`-rc.N`) as a promise: they are the surface under test, not a release.
- Bugs. A behaviour the documentation says is wrong, or says nothing about, is not protected because
  somebody depends on it (section 4).
- When the minimum Go version of the library modules is raised: see below.

The library modules build with every Go release from the floor in [Supported
platforms](#supported-platforms) up, and CI proves it with exactly that toolchain. Decided (owner,
2026-12-07): the floor is the `go` directive of `kit` and the drivers, it stays low, and it is never
raised automatically when the toolchain follows a new Go release (#69).

> **PENDING OWNER DECISION (#27).** Whether a raise of the floor is allowed in a minor release or
> only in a major one, and how far behind the newest Go release it may stay, is not decided. Until
> it is, a raise is not promised in either direction. The decision MUST be made before `v1.0.0`.

## 4. Exceptions

Two cases justify a change that this page would otherwise call breaking. In both, the change MUST be
called out in the CHANGELOG, and the version that ships it MUST say so in its release notes.

1. **Security.** A vulnerability that cannot be fixed compatibly MAY be fixed in a minor or patch
   release, with the smallest break that closes it. The CHANGELOG entry goes under "Security",
   describes what a consumer has to change, and the fix is released together with an advisory
   (SECURITY.md). A security rule in AGENTS.md section 3 is never relaxed to stay compatible.
2. **A bug against the documentation.** If the code does something the documentation or a doc
   comment says it does not do, the code is fixed. If it is the documentation that is wrong, the
   documentation is fixed in a patch release and, when the wrong text had been relied on in practice,
   the old behaviour is kept and documented.

Neither exception covers a design change that only seems like a good idea. Those wait for v2.

## 5. Deprecation

1. **Announce.** In a minor release, mark the item deprecated at the place section 2 names for its
   surface (a `Deprecated:` comment, a start-up warning, a response header, a docs entry), name the
   replacement, and add a "Deprecated" entry to the CHANGELOG. The replacement MUST exist in the same
   release. The one exception is something unsafe to use that has no successor: the notice then says
   why and what to do instead, and the CHANGELOG entry says the same.
2. **Keep working.** A deprecated item keeps its behaviour, its tests, and its documentation for the
   rest of v1. A patch release never deprecates anything.
3. **Remove only in the next major.** Removal is a breaking change, so it happens in `v2.0.0` at the
   earliest, and only for items that were deprecated in at least one released v1 minor before that
   `v2.0.0` release candidate. The v2 release notes list every removal with its replacement.
4. **Linters see it.** Because the notice is a standard `Deprecated:` paragraph, `staticcheck` and
   `gopls` flag the uses in consumers' code without any weft tooling.

## 6. Supported versions, upgrades and backports

- **Supported:** the latest v1 minor release receives all fixes. An older minor receives none, and
  does not need to: upgrading within v1 is safe by definition. When `v2.0.0` ships, the last v1
  minor continues to receive security and data-loss fixes for 12 months.
- **Branches:** `dev` is the next minor release and `main` is the latest release made from `dev`
  (WORKFLOW.md). From `v1.0.0` there is also a long-lived maintenance branch `release/v1`, created at
  the `v1.0.0` tag. A fix for the released version lands on `dev` first, then is cherry-picked
  (`git cherry-pick -x`) onto `release/v1`, which is tagged `v1.N.(P+1)` without waiting for
  unreleased features on `dev`. A patch cut from `release/v1` is a tag only: `main` does not move for
  it, and the next release made from `dev` contains the same fix. When `dev` releases a new minor,
  `release/v1` is brought up to that tag by merging it (no history rewrite). While `dev` holds nothing
  but fixes, a patch may still be released from `dev` as today. After `v2.0.0`, `release/v1` is the
  only branch that receives v1 fixes. The release scripts today release only from `dev`; teaching them
  `release/v1` is part of hardening release automation (#29).
- **Mixed versions:** two instances of adjacent v1 releases (`v1.N` and `v1.N+1`, or any two patches)
  MUST be able to run side by side against the same Redis, MongoDB and bus during a rolling upgrade.
  Events, tokens, pub/sub messages, keys and service-to-service calls interoperate in both directions.
  Rolling a release back by one is safe for the same reason (the two-step rule of 2.6). Tests of this
  are #23. Two instances more than one minor apart (`v1.N` and `v1.N+2`) are not promised to run side
  by side, so this is not a skip-release rolling guarantee. A stop-the-world upgrade across several
  minors is still safe, because every release reads what earlier ones wrote.
- **Upgrade steps for a consumer:** `go get github.com/omarmaarouf18/weft/kit@v1.X.Y` and the same
  for each driver, rebuild, run the tests; read the CHANGELOG's "Deprecated" entries when planning.
  No code change is required.

### Supported platforms

| | Supported | How it is checked |
|---|---|---|
| Go (library modules) | **1.26.0** and later: the `go` directive of `kit/go.mod`, the same in every driver | CI job "Go floor" builds, vets and runs `go test -race` on kit and every driver with Go 1.26.0 exactly; every other job uses the pinned toolchain (`tools/versions.env`) |
| Why 1.26.0 | the dependencies set it: OpenTelemetry and gRPC require Go 1.26.0 themselves, so a lower floor could not build | `scripts/go-floor.sh` prints the dependency that holds the floor |
| Operating systems and architectures | linux/amd64, linux/arm64, linux/386, linux/arm, darwin/amd64, darwin/arm64, windows/amd64, windows/arm64, freebsd/amd64, all with `CGO_ENABLED=0` | tests run on linux/amd64; the others are built and vetted in the "Go floor" job |
| Container images | linux/amd64 | `.github/workflows/images.yml` |
| Redis | 6.2 or later (`GETDEL`, `SET ... KEEPTTL`) | CI tests against Redis 7; 6.2 is the documented minimum ([drivers](drivers.md)), not tested |
| MongoDB | **6.0, 7.0, 8.0 and 9.0** | CI jobs "MongoDB 6.0" to "MongoDB 9.0" run the tests of every module with MongoDB tests (`scripts/mongo-test.sh`) on each; the gate and the stack smoke test use MongoDB 7. 6.0 has had no fixes from MongoDB since July 2025 ([lifecycle](https://www.mongodb.com/legal/support-policy/lifecycles)). `go.mongodb.org/mongo-driver/v2` also connects to 4.4 and 5.0, which are not tested |

`scripts/check-versions.sh` refuses a tree where the floor in this table differs from `kit/go.mod`.

## 7. How a change is judged

An author or reviewer asks, for each change that touches a part in section 2:

1. Could a correct existing consumer fail to build, start, or behave differently? If yes, it is
   breaking and does not go into v1. Redesign it as an addition plus a deprecation.
2. Does old data, an old token, an old event, or an old client still work? Does a v1.N instance still
   work next to this one?
3. Does it add something to an interface that a driver or a consumer implements?
4. Is the new thing documented, tested, and listed in the CHANGELOG under "Added" (or
   "Deprecated" with its replacement)?
5. Does it come under an exception (section 4)? If so, say which and say it in the CHANGELOG.

The CHANGELOG's headings from `v1.0.0` are Added, Changed, Deprecated, Fixed, Security. "Breaking" is
used only for `v0.x` and for a major version. "Changed" holds only what this page does not cover
(dev-only behaviour, performance, message text), because a change to covered behaviour is breaking by
definition. `.github/pull_request_template.md` and the issue briefs still say Breaking / Added /
Fixed and are updated when the headings switch at `v1.0.0`.

### The Go API check in CI

The Go API part of section 2.1 is enforced by a machine, not only by review. Every pull request runs
the `API compatibility` job (`scripts/api-check.sh`; locally `make api-check`). For `kit` and each
driver it compares the exported API of the pull request, as merged, with the exported API of the
base commit, using [`apidiff`](https://pkg.go.dev/golang.org/x/exp/cmd/apidiff) (pinned in
`tools/versions.env`), and fails on any incompatible change. It is a required check of `dev`.

- **What it flags:** what `apidiff` calls incompatible: a removed or renamed package, type, function,
  method, field, constant or variable, a changed signature, type or constant value, and a method added
  to an exported interface (a driver or a consumer that implements it stops compiling; section 2.1).
  Additions are not breaking and are only listed in the job log. `internal/` packages are not part of
  the API. A removed library module or a changed module path counts as a break.
- **What it does not flag:** everything outside the Go API (environment variables, HTTP, events,
  formats, behaviour). The golden tests of section 8 and review cover those. A change in behaviour
  with the same signature passes this check and may still be breaking.
- **It fails closed.** A module that cannot be loaded (a compile error on either side, a missing base
  commit) fails the job; it is never read as "no breaks".

**Allowing an intended break.** Before `v1.0.0-rc.1` an owner-approved cleanup may break the API
(section 1). To let one through, add one line per change to
[`.github/api-breaks.allow`](../.github/api-breaks.allow) in the same pull request:

```
<module> | <change exactly as the check prints it> | <why, and who approved it>
```

The module is the directory (`kit`, `drivers/redis`), the change is the line the failing job printed
after the module name, and the reason is required. An entry allows exactly that change in that
module and nothing else, so a second break in the same pull request still fails. The file is part of
the diff, so the owner sees every break in review. The check prints allowed breaks as such, and notes
entries that no longer match anything: remove them once the change is in the base.

From `v1.0.0-rc.1` an entry is a decision to ship a `v2`: it needs the owner's explicit approval
named in the reason (section 1), and the check does not make that decision. After a `v1.0.0` release,
the file is emptied; run `scripts/api-check.sh --base kit/v1.0.0` (any release tag works as the
base) to compare a branch with what consumers have.

## 8. Open items

| Item | Where | State |
|---|---|---|
| Fate of the legacy auth modes (HS256, shared headers) | 2.5 | done, removed ([ADR 0010](adr/0010-remove-legacy-auth-modes.md)) |
| Go version floor for the library modules | 3, 6 | floor 1.26.0 tested in CI ([Supported platforms](#supported-platforms)); when it may be raised is open, **#27** |
| How capability interfaces grow without breaking drivers | 2.1 | done, [ADR 0009](adr/0009-extensible-driver-contracts.md), [How capabilities grow](drivers.md#how-capabilities-grow) |
| Tagging of a multi-module repository | 1 | done, [Module versions](WORKFLOW.md#module-versions) |
| Exact list of metrics and log fields | 2.8 | done (#22), pinned to [OPERATIONS.md](OPERATIONS.md) by tests |
| Freeze of the env-var, HTTP, gateway, event and format contracts as golden tests | 2.2 to 2.7 | done (#16 to #21); the format fixtures are listed in 2.6 |
| API-compatibility check in CI | 7 | done, [The Go API check in CI](#the-go-api-check-in-ci) |
| Upgrade path of generated code | 3 | **#54** |
| Release scripts for `release/v1` | 6 | **#29** |
