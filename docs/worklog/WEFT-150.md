# WEFT-150: testutil fakes for KV faults, limiter flush, claims and peers

## Changed

- `kit/testutil/faults.go`: `FaultKV` (`NewFaultKV(now)`), an in-memory `kv.Store` that fails per
  operation and key (`FailOn(op, keyPrefix, err)`, `FailWhen(fn)`, constants `OpGet`, `OpSet`,
  `OpDelete`, `OpTake`, `OpReplace`), empties with `Flush` (the fault function and the clock stay)
  and reports `Has` and `TTL` without going through faults. `Limits` (`NewLimits(now)`), a
  `ratelimit.Store` with `Flush` and `Calls(prefix)`.
- `kit/testutil/tokens.go`: `Tokens.Claims(userID)` and `Tokens.IssueClaims(t, claims)` sign claims
  exactly as given (expired, wrong role, other issuer) with the Tokens key and key id, so a test can
  prove the verifier refuses them without importing `golang-jwt` itself.
- `kit/testutil/peer.go`: `PeerState(name)`, the verified-certificate `tls.ConnectionState` that
  `tlsx.PeerName` reads.
- `kit/testutil/fakes_test.go`: both fakes pass `kvtest.Run` and `ratelimittest.Run`;
  `TestOnlyTestsImportTestutil` fails when production code imports `kit/testutil` or a weft
  test-helper package.
- `docs/getting-started.md`, `docs/DEPENDENCIES.md`: the new helpers; `golang-jwt` is also used by
  `kit/testutil` (tests only).

Suggested CHANGELOG entry (Unreleased, kit):

- `testutil`: the fakes every port rewrote (#150). `FaultKV` is an in-memory `kv.Store` that fails per
  operation and key (`FailOn`, `FailWhen`), empties with `Flush` and reports `TTL`; `Limits` is a
  `ratelimit.Store` with `Flush` and `Calls`; `Tokens.Claims` and `Tokens.IssueClaims` sign any
  claims (expired, wrong role) so a test can prove the verifier refuses them; `PeerState(name)` plays
  a verified peer certificate. A test keeps `testutil` out of every non-test file.

## Decisions

- Test-helper packages (package name ending in `test`, such as `kvtest` or PR 129's `storetest`) may
  import `testutil`; production code may import neither `testutil` nor such a helper, so the fakes
  cannot reach it through one.
- `Tokens` keeps its key behind a pointer so the struct stays comparable (no API break).
- `FaultKV.SetNX` waits for PR 153, which adds `SetNX` to `kv.Store`.
- The ports keep their own copies for now; they can delete them once PR 129 and this land.

## Verification (literal output)

```
[timing] total 229.9s
gate stamp written for tree 30b8e721ce86
GATE PASSED
```

CI on e09bb9f: Gate, API compatibility, Stack smoke test, Go floor and CodeQL passed.

## Not verified

- govulncheck locally: the vulnerability database was unreachable offline; CI checks it.
