# WEFT-37: fuzz targets and goroutine-leak checks

Issue #37. Branch `claude/project-thread-7ty9bj`, from `dev` @ 801087a.

## Changed

- Fuzz targets, each with a seed corpus that runs in every `go test`:
  `FuzzVerify`, `FuzzVerifySignedPayload`, `FuzzDecodeJWKS`, `FuzzParseKeys` (`kit/auth/jwt`);
  `FuzzEnvParsers`, `FuzzEnvList` (`kit/config`); `FuzzPageFrom` (`kit/httpx`); `FuzzStoredFile`
  (`kit/storage`, beside the existing `FuzzIsCanonicalUUID`); `FuzzPeerName` (`kit/tlsx`);
  `FuzzFrames` (`kit/ws`). They check properties (only a signed token verifies, `Size` agrees with
  `OpenFile`, a page offset never wraps), not only the absence of panics.
- `goleak` in `TestMain` of `kit/bus`, `kit/ws` and `kit/auth/jwt`, plus tests that stop each
  goroutine owner at an awkward moment. Test-only dependency (`docs/DEPENDENCIES.md`); it adds two
  `go.sum` lines to every module that requires `kit`.
- `kit/ws`: two leaks the new tests found, each with a regression test.
  - `Conn.Join` racing with the connection's close left the dead connection in the room for good
    (`TestJoinDuringCloseLeavesNoRoom`). `Join` and `Leave` now hold the connection's lock throughout.
  - A connection that arrived after `Hub.Close` was served and never disconnected
    (`TestClosedHubServesNobody`). It is now closed with code 1001 (going away) and `Serve` returns
    an error.
- `scripts/fuzz.sh`, `make fuzz`, `.github/workflows/fuzz.yml`: every target for 10 s on a pull
  request and 5 min nightly.

## CHANGELOG text (for the owner to fold in)

- Fixed, `ws`: a connection that joined a room while it was being closed stayed in the room's
  membership forever; a connection that arrived after `Hub.Close` was never disconnected (#37).

## Decisions

- The fuzz job is its own workflow, not a stage of the gate: it needs time, not a verdict per commit,
  and it is not a required check.
- A JWKS refresh has no background goroutine (it runs on the request that needs it), so the `jwt`
  leak tests cover a hanging issuer and repeated refreshes.

## Verification

The literal `make check` tail is in the pull request.
