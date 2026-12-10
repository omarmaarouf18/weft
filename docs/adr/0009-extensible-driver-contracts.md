# 0009: Extensible driver contracts

- Status: accepted
- Date: 2026-12-10

## Context

Drivers implement `service.Driver` and one or more capability interfaces. Adding a method to any of
those interfaces breaks third-party implementations, while v1.x promises source compatibility. The
service also exposes capability values as fields, and instruments its bus before application code uses
it. New optional behavior therefore needs a defined extension and discovery path.

## Decision

1. Do not add methods to `service.Driver`, `bus.Bus`, `kv.Store`, `pubsub.PubSub`, or
   `ratelimit.Store` during v1.x.
2. Add behavior to an existing capability through a separate optional interface. A driver may
   implement the optional interface in addition to the existing one; callers discover it by type
   assertion and must handle its absence. Optional interfaces do not change the existing capability's
   required behavior.
3. For bus implementations installed on `Service`, callers assert optional interfaces on
   `bus.Unwrap(s.Bus)`. The service instruments `s.Bus`, and the instrumentation wrapper promises only
   the `bus.Bus` methods. `bus.Unwrap` returns the wrapped implementation for the kit's instrumented
   bus and returns an unwrapped bus unchanged. For `s.KV`, `s.PubSub`, and `s.Limits`, callers may
   assert optional interfaces directly on the field values because the service does not wrap them.
4. A genuinely new top-level capability adds a field to both `service.Capabilities` and
   `service.Service`, plus handling in `Service.Provide`. New service configuration may add fields to
   `service.Config`. These additive exported-struct fields are compatible under this policy: consumers
   must use keyed struct literals and must not depend on the exact field set. Existing `Service` fields
   are not renamed or removed during v1.x. A new capability is optional unless a caller explicitly
   requires it.
5. Keep `bus.Unwrap` as the supported way to recover the concrete bus from the instrumentation wrapper.
   Do not require the wrapper to forward arbitrary optional interfaces; doing so would make optional
   interface availability depend on which wrappers happen to be present.

## Consequences

- Adding a new method to an existing driver or capability interface is a v1.x breaking change and is
  not permitted.
- Optional interfaces need their absence behavior documented and tested. Callers must not assume every
  driver implements them.
- New top-level capabilities require an additive `Capabilities` field, an additive `Service` field,
  `Service.Provide` wiring, documentation, and tests.
- An external-package compatibility test compiles a minimal driver and bus using the stable interfaces,
  and demonstrates optional bus behavior through `bus.Unwrap`.
