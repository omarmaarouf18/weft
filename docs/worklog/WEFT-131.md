# WEFT-131: pubsub: let a subscriber skip its own messages

Issue #131. PR #161, branch `claude/project-thread-zj6b91`, targets `dev`.

## Changed
- `kit/pubsub`: `SubscribeSkipOwn` and the optional `OwnSkipper` interface leave out this instance's
  own messages without changing the payload. `ErrSkipOwnUnsupported` for implementations without it.
  `Memory.NewInstance` stands for another instance on the same in-process broker.
- `kit/pubsub/pubsubtest`: `RunSkipOwn`, a separate conformance suite for `OwnSkipper`
  implementations. `Run` is unchanged.
- `drivers/redis`: `PubSub` implements `pubsub.OwnSkipper`. Publish registers (channel, payload)
  with matching skip-own subscriptions before `PUBLISH`; the first matching copy is dropped, and
  unseen echoes expire after a minute. The registry sits behind a pointer so `PubSub` stays
  comparable.
- `docs/drivers.md`: a paragraph on `SubscribeSkipOwn`.

## Changelog text (to fold in)
### Added
- `kit/pubsub`: `SubscribeSkipOwn` and the optional `OwnSkipper` interface leave out this instance's
  own messages without changing the payload (#131). `Memory.NewInstance` stands for another instance
  on the same in-process broker. `pubsubtest.RunSkipOwn` is its conformance suite.
- `drivers/redis`: `PubSub` implements `pubsub.OwnSkipper`.

## Decisions
- An optional interface plus a helper, not a `Subscribe` option: `Subscribe`'s channels are
  variadic, and adding a method to `pubsub.PubSub` would break other implementations.
- No envelope on the wire, so older instances and other languages on the same channels keep working.
- `kit/ws` keeps its own envelope; moving it over is a separate change.

## Verification (literal output)
```
API CHECK PASSED: no unallowed breaking changes   (against dev accc413; additions only)
GATE PASSED
```

## Not verified
- govulncheck: vuln.go.dev is not reachable from the agent's container; CI checks it.
