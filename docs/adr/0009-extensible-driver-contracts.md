# 0009: Extensible driver contracts

- Status: accepted
- Date: 2026-12-10

## Context

Drivers implement `service.Driver` and one or more capability interfaces
([ADR 0005](0005-stack-neutral-core-and-drivers.md)). Adding a method to any of those interfaces
breaks third-party implementations, while v1.x promises source compatibility
([ADR 0008](0008-v1-compatibility-policy.md), [COMPATIBILITY.md section 2.1](../COMPATIBILITY.md#21-go-api-of-kit-and-the-drivers)).
The service also exposes capability values as fields, and instruments its bus before application code
uses it. New optional behavior therefore needs a defined extension and discovery path.

## Decision

1. Do not add methods to `service.Driver`, `bus.Bus`, `kv.Store`, `pubsub.PubSub`, or
   `ratelimit.Store` during v1.x.
2. Add behavior to an existing capability, or to `service.Driver` itself, through a separate optional
   interface. A driver may implement the optional interface in addition to the existing one; callers
   discover it by type assertion and must handle its absence. For `service.Driver`, the caller is the
   service: it asserts the optional interface on each registered driver and keeps today's behavior for
   drivers that lack it. Optional interfaces do not change the existing interface's required behavior.
3. For bus implementations installed on `Service`, callers assert optional interfaces on
   `bus.Unwrap(s.Bus)`. The service instruments `s.Bus`, and the instrumentation wrapper promises only
   the `bus.Bus` methods. `bus.Unwrap` returns the wrapped implementation for the kit's instrumented
   bus and returns an unwrapped bus unchanged. Calls made on the unwrapped value bypass the
   instrumentation, so they are not counted in the `bus_*` metrics: use it for optional interfaces and
   keep `Publish` and `Subscribe` on `s.Bus`.
4. The kit does not wrap `s.KV`, `s.PubSub`, or `s.Limits` during v1.x: the value a driver passes to
   `Service.Provide` is the value on the field, so callers may assert optional interfaces directly on
   it. Wrapping one later would hide those interfaces from code that asserts directly, which is a
   breaking behavior change even if an `Unwrap` function were added with it, so it waits for v2.
5. A genuinely new top-level capability adds a field to both `service.Capabilities` and
   `service.Service`, plus handling in `Service.Provide`. New service configuration may add fields to
   `service.Config`. These additive exported-struct fields are compatible under this policy: consumers
   must use keyed struct literals and must not depend on the exact field set. `service.Config` and
   `service.Capabilities` are comparable today and stay comparable: a new field must not be a slice,
   map, function, or a struct containing one (COMPATIBILITY.md section 2.1). Existing `Service` fields
   are not renamed or removed during v1.x. A new capability is optional unless a caller explicitly
   requires it.
6. Keep `bus.Unwrap` as the supported way to recover the concrete bus from the instrumentation wrapper.
   Do not require the wrapper to forward arbitrary optional interfaces; doing so would make optional
   interface availability depend on which wrappers happen to be present.
7. Conformance checks for a new optional interface ship as a separate, opt-in helper in the
   capability's conformance package (for example a `bustest.RunDeadLetterReplay` next to
   `bustest.Run`). The helper skips with `t.Skip` when the implementation under test does not
   implement the interface. The existing entry points (`bustest.Run`, `kvtest.Run`, `pubsubtest.Run`,
   `ratelimittest.Run`) never gain cases that a driver passing them today would fail, because the
   conformance suites are part of the covered API and tightening them is breaking.

## Consequences

- Adding a new method to `service.Driver` or an existing capability interface is a v1.x breaking change
  and is not permitted.
- Optional interfaces need their absence behavior documented and tested. Callers must not assume every
  driver implements them.
- New top-level capabilities require an additive, comparable `Capabilities` field, an additive
  `Service` field, `Service.Provide` wiring, documentation, and tests.
- Instrumenting `s.KV`, `s.PubSub`, or `s.Limits` in v1.x happens inside the drivers or in application
  code, not as a kit wrapper on the service fields.
- An external-package compatibility test (`kit/service/compat_test.go`) runs a driver and a bus written
  only against the stable interfaces next to one that adds an optional interface. It shows that the
  service publishes, subscribes and closes through both, that `bus.Unwrap(s.Bus)` returns the
  driver's own bus, that the optional interface is found when present and reported absent when not,
  and that `Config` and `Capabilities` stay comparable.
