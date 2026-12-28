# WEFT-saas-core-fixes: bring saas-core's recent service fixes to the ports

saas-core pull requests 66, 67, 68, 69, 72, 73, 75, 80, 81, 82, 84 and 88, checked one by one against the ports on
`dev`. 71 needed nothing here: the port already does it. The chat side of 75 and 84 came with weft #192 and #193.

## Changed
- `ports/saas-user`, `ports/saas-auth`: messages for the client no longer include text of internal errors (66).
- `ports/saas-user`, `ports/saas-auth`, `ports/saas-chat`: query strings of calls between services are built with
  `url.Values` (67).
- `ports/saas-auth` `GET /auth/audit-log`: pages with a cursor; a failed read answers 500 (73).
- `ports/saas-user`: the courier sees the price and the customer's contact in the states where the job needs them (80).
- All four: one reading of the page parameters of the reviewer lists, on `httpx.PageFrom` (82).
- `ports/saas-user`, `ports/saas-auth` `internal/docstorage`: encrypted documents carry the id of their key; documents
  without one are still read (72). A document sealed by saas-core is a fixed test vector.
- `ports/saas-auth`: failed reviewer checks lock the client that made them, also when chat-service relays them;
  `ports/saas-notification` sends the reviewer's address with the check (84, 88).
- `ports/saas-notification`: every event of the stream has an `id`, and a client that reconnects with `Last-Event-ID`
  gets the unread notifications it missed (68).
- `kit/ws`: `Hub.Shutdown(ctx)`, a `Close` that waits for the handlers still running. `kit/service`:
  `Service.OnDrain(fn)`, called when the HTTP server starts to drain, so that open streams end instead of holding
  the shutdown until its timeout. Used by `services/notification`, `ports/saas-chat` and `ports/saas-notification` (69).
- Account deletion (75): `DELETE /auth/user` in `ports/saas-auth` with 30 days to come back and an hourly erase;
  `/users/internal/account/close` and `/erase` in `ports/saas-user`; `/notifications/internal/account/erase` in
  `ports/saas-notification`. The internal routes accept only the certificate of `auth-service`.
- Sign-in on a new device with an Android restore key (81): `/auth/restore-key/*` in `ports/saas-auth`, off until
  `RESTORE_KEY_RP_ID` and `RESTORE_KEY_ORIGINS` are set.

## Decisions
- The rules of the product stay in the ports. Only the shutdown part went to the kit, because every service with
  sockets or streams needs it.
- Restore keys are deleted inside `revokeAll`, not at each caller, so the second revocation after a saved change
  (`reRevokeAfterPersist`) removes them too. saas-core deletes them only at the first one.
- The restore-key challenges use the kit's key-value store (`Take`), not a Redis client.
- The one-off command that re-encrypts old documents is not ported, like the other operations commands of saas-core.

## CHANGELOG text (for the owner to fold in)
- kit: `ws.Hub.Shutdown` waits for running message handlers; `service.Service.OnDrain` ends open streams when the
  server drains.
- saas-auth, saas-user, saas-notification: account deletion with a 30-day return window.
- saas-auth: Android restore keys (off by default); paged `GET /auth/audit-log`.
- saas-notification: `Last-Event-ID` replay.
- saas-auth, saas-user: encrypted documents carry a key id.

## Questions for the owner
- None.

## Verification (literal output)
In the pull request: this file cannot contain the output for the tree it belongs to.

## Not verified
- The calls between the ports over mTLS as built images, and saas-core's e2e suite against this change.
- Restore keys with a real Android device.
