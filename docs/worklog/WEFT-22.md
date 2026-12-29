# WEFT-22: Pin Prometheus metric names, label keys, and security event log fields against docs/OPERATIONS.md

## Changed
- `docs/OPERATIONS.md`: added `### Security event log fields` under `## Logs` listing the 10 JSON keys written by `httpx.Auditor` (`time`, `level`, `msg="security_event"`, `timestamp`, `event_type`, `service`, `actor_id`, `tenant_id`, `detail`, `client_ip`) and noting they are frozen under `docs/COMPATIBILITY.md` section 2.8. The existing metrics table already matched the code (all 12 metrics and their label keys), so no metric row needed correction.
- `kit/service/metrics_doc_test.go`: added `TestMetricsMatchDocs` that runs a dev service with an isolated `obs.NewRegistry()`, makes an HTTP request, publishes and handles a bus message on the in-memory bus, scrapes `GET /metrics`, and compares metrics and label keys in both directions against `docs/OPERATIONS.md` while asserting every documented row is covered either here or in the explicit `driverOwned` list.
- `drivers/redis/metrics_doc_test.go`: added `TestMetricsMatchDocs` using `miniredis`, `newService` (isolated `obs.NewRegistry()`), and `redis.BacklogEvery(20*time.Millisecond)` to verify the four Redis bus backlog gauges (`bus_consumer_pending`, `bus_consumer_lag`, `bus_stream_length`, `bus_dead_letters`) and all emitted families against `docs/OPERATIONS.md` in both directions.
- `drivers/grpc/metrics_doc_test.go`: added `TestMetricsMatchDocs` reusing `newService` and `g.Server()` (isolated `obs.NewRegistry()`), calling the health RPC, and verifying `grpc_server_handled_total` and `grpc_server_handling_seconds` (plus all emitted families) against `docs/OPERATIONS.md` in both directions.
- `kit/httpx/audit_doc_test.go`: added `TestAuditLogFieldsMatchDocs` emitting one event via `WithAuditOutput` and comparing its JSON keys (and `msg="security_event"`) in both directions against `docs/OPERATIONS.md`.

## Decisions
- Added the security event log fields table under `## Logs` in `docs/OPERATIONS.md` because `docs/SECURITY.md` only lists auth `event_type` values, not the full JSON line keys (`time`, `level`, `msg`, `timestamp`, ...).
- Repeated the small Markdown table and Prometheus text parsers in each of the three metric test files so no exported helper is added to `kit` and `kit/internal` is not imported from drivers.
- Used `s.Metrics.Render` in `drivers/redis` and `drivers/grpc` (and `GET /metrics` in `kit/service`), always with an isolated `obs.NewRegistry()` via `service.WithRegistry` so other tests in each package cannot pollute the scraped families.
- In `kit/service` and `drivers/redis`, allowed the brief polling loop to fall through on timeout into the bidirectional comparison so a renamed metric fails with messages naming both the undocumented emitted metric and the missing documented metric.

## Questions for the owner
- For CHANGELOG: Added: contract tests pinning the Prometheus metric names, label keys, and security event JSON log fields against `docs/OPERATIONS.md` (#22). (work stopped here? no)
- `docs/COMPATIBILITY.md` section 2.8 and section 8 still note #22 as open ("The exact list is frozen in #22." / "**#22**"); that file was outside the allowed paths for this task, so update it when closing #22. (work stopped here? no)

## Verification (literal output)
`make check` passes (it is what lets this be committed). The new tests pass 10 times in a row with `-race`
(`kit/service`, `kit/httpx`, `drivers/redis`). Seven deliberate breaks in copies of the tree each failed the
right test and named the metric, label or field: renamed, extra and mislabelled rows in the document, a renamed audit
field, and renamed metrics in `drivers/redis` and `drivers/grpc`.

## Not verified
- The backlog gauges are checked on miniredis, not on a real Redis.
