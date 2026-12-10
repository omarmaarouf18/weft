# WEFT-10: Extensible driver contracts

## Changed
- `docs/COMPATIBILITY.md`: section 2.1 says `service.Driver` and the capability interfaces stay unchanged in v1.x and links the rule; section 8 marks #10 done.
- `docs/drivers.md`: new section "How capabilities grow": optional interfaces (for capabilities and for `service.Driver`), discovery through `bus.Unwrap(s.Bus)` with an example, the promise that `s.KV`, `s.PubSub` and `s.Limits` are not wrapped in v1.x, comparable `Config`/`Capabilities`, opt-in conformance helpers, links to ADR 0005, 0008 and 0009.
- `docs/adr/0009-extensible-driver-contracts.md`, `docs/adr/README.md`: record the decision.
- `kit/service/compat_test.go`: an external-package test with a bus written only against `bus.Bus` and one that adds an optional interface. For both it publishes and subscribes through `s.Bus`, checks `bus.Unwrap(s.Bus)` returns the driver's own bus, that the optional interface is found only when present, and that `Shutdown` closes the bus once. Compile-time checks keep `service.Config` and `service.Capabilities` comparable.
- `kit/bus/instrument.go`: the `Unwrap` doc comment says it is the route to optional interfaces and that calls on its result bypass the `bus_*` metrics. Comment only, no behaviour change.

## Decisions
- No methods are added to `service.Driver`, `bus.Bus`, `kv.Store`, `pubsub.PubSub` or `ratelimit.Store` in v1.x; new behaviour, including for `Driver`, arrives as optional interfaces found by type assertion. See [ADR 0009](../adr/0009-extensible-driver-contracts.md).
- Optional bus interfaces are asserted on `bus.Unwrap(s.Bus)`; the instrumentation wrapper promises only `bus.Bus` and does not forward optional interfaces.
- The kit does not wrap `s.KV`, `s.PubSub` or `s.Limits` in v1.x. The review offered two options: this promise, or adding an `Unwrap` in the same release as any wrapper. I chose the promise, because a new wrapper would hide optional interfaces from code that already asserts directly on the field, and an `Unwrap` added at the same time does not fix that code.
- New `Config`/`Capabilities` fields are additive and keep both structs comparable (keyed literals required of consumers).
- Conformance checks for a new optional interface ship as separate opt-in helpers that skip when the interface is absent; the existing `Run` entry points never gain cases a passing driver would fail.

## Questions for the owner
- None. Work did not stop on a question.

## Commits
- `68296e9 docs(#10): define extensible driver contracts`: the first pass. Its type is `docs`, but it also added `kit/service/compat_test.go`; the follow-up commits below are typed by what they change.
- `c030076 test(#10): prove a legacy bus keeps working beside an optional interface`
- `docs(#10): ...`: the review fixes to the ADR, drivers.md, COMPATIBILITY.md, the `Unwrap` comment and this worklog.

## Verification (literal output)
`go test -race ./service ./bus` in `kit/` (with all changes):
```text
ok  	github.com/omarmaarouf18/weft/kit/service	16.630s
ok  	github.com/omarmaarouf18/weft/kit/bus	3.809s
```

`make check` for `c030076` (its tree is `1ee48bd31593`, the tree the stamp names):
```text
[timing] total 51.8s
gate stamp written for tree 1ee48bd31593
GATE PASSED
```

The first pass `68296e9` has tree `32c23eb8d545`; the gate stamped it at 09:51:33Z (`make commit` refuses an unstamped tree), but that run's output was not copied here. The two stamps the first version of this worklog quoted (`44a1313358a0`, `b3e6a2f519ec`) were earlier trees of the same work, not the committed one.

The docs commit's own `make check` output cannot appear in this file without changing the tree it stamps; it is pasted in the pull request.

## Not verified
- The example in `docs/drivers.md` uses a hypothetical `bus.DeadLetterReplayer`, so it is not compiled. The same pattern is compiled and run in `kit/service/compat_test.go`.
