# WEFT-33: the OTLP driver against a real collector (issue #33)

## Changed
- `services/e2e/tracing`, `scripts/otlp-test.sh`, `make otlp-test`, CI job "OpenTelemetry collector": one request
  that uses HTTP, gRPC and the bus is exported to a real collector (0.167.0, pinned by digest) and read back from
  its file as one linked trace.
- `drivers/otlp/outage_test.go`: 6000 requests with a collector that refuses connections, and one that hangs.
- `drivers/otlp/warnings.go`: a failed export is logged to the service's logger at most once a minute. Before,
  the OpenTelemetry SDK printed every failed batch to stderr (12 lines for those 6000 requests).
- `drivers/otlp/tracing.go`: **bug the real collector showed.** A service call made from a bus handler had no client
  span: otelhttp took the tracer from the publisher's span in the context, which records nothing in this process.
- `docs/OPERATIONS.md`, `docs/ARCHITECTURE.md`, `drivers/otlp/driver.go`: they said the bus creates spans. It only
  carries the trace context, so the text says that.
- `services/go.mod`: requires `drivers/grpc` and `drivers/otlp`, for the test only.

## Decisions
- The collector is started by a script, not as a CI service container: service containers start before the
  checkout, so they cannot get a configuration, and the same script runs locally.
- The test is in `services`, not in `drivers/otlp`: it needs `drivers/grpc`, and a driver must not make its
  consumers depend on another driver. `services` is never published.
- The driver sets OpenTelemetry's global error handler, as it already sets the global tracer provider.
- `go mod tidy -diff` in `drivers/otlp` was already clean; nothing to commit there.

## Questions for the owner
- Should the bus create its own spans (one for publish, one per handled message)? The issue lists "bus" spans;
  today only calls made by a handler show up. It needs a new hook in `obs.Tracing`. (work stopped here? no)
- For CHANGELOG: Fixed: service calls made from a bus handler get a client span. Changed: `drivers/otlp` logs export failures at most once a minute through the service's logger.

## Verification (literal output)
`make check` and `make otlp-test` pass. The outage test fails with a synchronous exporter (slowest request
10.01s) and without the error handler (the failure printed 12 times).

## Not verified
- The new CI job has not run on GitHub; its script ran locally.
- TLS to the collector and API-key headers against a real backend.
