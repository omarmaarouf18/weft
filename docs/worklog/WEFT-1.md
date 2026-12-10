# WEFT-1: port saas-core chat-service onto weft

## Changed
- kit/ws: `Options.Subprotocols` (additive) so a browser can authenticate through
  Sec-WebSocket-Protocol. Separate commit; **needs owner approval** (exported kit API, AGENTS.md §6).
- ports/saas-chat: the port (new module, added to go.work).
- .github/workflows/ci.yml: MongoDB service + TEST_MONGO_URI in the gate job, so the store contract
  test exercises the real MongoStore.
- docs/ports/saas-chat.md: size, contract, intentional changes, migration notes.
- ports/saas-chat/staging/: overlay + script that runs saas-core's staging stack and e2e suite with
  the original chat-service and with the port, and diffs the results.
- Fix: an invalid user token is 403 on POST /chat/tickets and 401 on GET /chat/tickets/mine, as the
  original answers (it was 403 on both). Regression test `TestTicketBadTokenStatus`.

## Decisions
- The port lives in this repo under `ports/` until kit v0.1.0 is released; saas-core can then take it.
- No `service.BehindGateway()`: the original does not check gateway certificate, and the reviewer console
  calls it on the internal network. Adding it later needs a skip list for `/chat/internal/` and the
  admin routes.
- Attachment links are signed in the service (kit storage has no signed URLs). If a second service
  needs signed links, move urlSigner into the kit.

## Questions for the owner
- Approve the kit/ws change? (work did not stop on it; the commit can be dropped)
- Keep `ports/` in weft, or move the port into saas-core after the release?

## Not verified
- MongoStore against a real MongoDB: not available on the build machine; CI runs it.
- The service against the real saas-core stack: the staging script is written and checked with
  `bash -n` only. Docker is not available on the build machine, so it has not been run.
