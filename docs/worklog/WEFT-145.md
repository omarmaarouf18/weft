# WEFT-145: ratelimit lockout under any Policy

Issue #145, PR #159.

## Changed
- `kit/ratelimit/lockout.go`: `NewLockout(store, prefix, Policy)` with `Locked`, `RecordFailure` and
  `Reset` locks a key after failures under any `Policy`, per client or as one global ceiling over all
  clients. It fails closed like the other limiters: no store, a store error or an invalid Policy
  reports locked for `max(Lockout, MaxLockout)` (5 min for an invalid Policy).
- `kit/ratelimit/ratelimit.go`: the package comment lists `Lockout`.
- `docs/THREAT_MODEL.md`: `TestLockoutFailsClosed` joins the fail-closed tests.

## Decisions
- `Window` restarts on every failure, as for every `ratelimit.Store` (pinned by `ratelimittest`,
  frozen for v1 by COMPATIBILITY.md). The doc comment says so instead of "within Window", and
  `TestLockoutWindowRestartsOnEachFailure` pins it: one failure every 4 min locks a 20-failure
  ceiling on the 20th.
- The doc comment warns that a global ceiling lets anyone lock every client out.

## CHANGELOG entry for the owner (Unreleased, kit)
- `ratelimit`: `NewLockout(store, prefix, Policy)` with `Locked`, `RecordFailure` and `Reset` locks a
  key after failures under any `Policy`, per client or as one global ceiling over all clients. It
  fails closed like the other limiters. As everywhere in the package, `Window` restarts on each
  failure; the doc comment says so and warns that a global ceiling lets anyone lock everybody out
  (#145).

## Verification
`make check`: GATE PASSED on the branch (govulncheck offline here; CI runs it).
