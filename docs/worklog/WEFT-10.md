# WEFT-10: Extensible driver contracts

## Changed
- `docs/COMPATIBILITY.md`, `docs/drivers.md`: state that existing driver/capability interfaces remain unchanged in v1.x and describe optional-interface discovery, including the bus instrumentation wrapper.
- `docs/adr/0009-extensible-driver-contracts.md`, `docs/adr/README.md`: record the decision for interface growth, additive `Config`/`Capabilities`/`Service` fields, and `bus.Unwrap`.
- `kit/service/compat_test.go`: compile a minimal external-style driver and bus against the stable interfaces, then exercise a representative optional bus interface through `bus.Unwrap`.
- `kit/bus/instrument.go`: document `Unwrap` as the route to optional interfaces hidden by instrumentation.

## Decisions
- Keep `service.Driver`, `bus.Bus`, `kv.Store`, `pubsub.PubSub`, and `ratelimit.Store` method sets stable through v1.x; add optional sibling interfaces for new behavior.
- Use keyed struct literals and do not rely on exact field sets so additive exported fields remain compatible. See [ADR 0009](../adr/0009-extensible-driver-contracts.md).
- Require optional bus interfaces to be discovered on `bus.Unwrap(s.Bus)`; the instrumentation wrapper promises only `bus.Bus`.

## Questions for the owner
- None. (work stopped here? no)

## Verification (literal output)
`go test ./kit/service ./kit/bus`:
```text
ok   github.com/omarmaarouf18/weft/kit/service 15.565s
ok   github.com/omarmaarouf18/weft/kit/bus 2.812s
```

`make check` (full-gate run before the worklog was added):
```text
[timing] total 62.1s
gate stamp written for tree 44a1313358a0
GATE PASSED
```

`make check` (with the worklog included):
```text
[timing] total 52.0s
gate stamp written for tree b3e6a2f519ec
GATE PASSED
```

`git diff --check`:
```text
(no output; exit status 0)
```

## Not verified
- None known.
