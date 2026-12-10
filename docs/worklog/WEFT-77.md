# WEFT-77: tickets from the saas-core app fail with invalid_context_id

Issue #77. Branch `agent/WEFT-77-ticket-text`, from `dev` @ 2c9b44b.

## Found

During the production smoke test of the port, opening a ticket from the app answered
`POST /api/v1/chat/tickets → 400`, then 429 (gateway log on the VM). The app sends the ticket's
subject and description as free text in `context_id` (saas-core
`frontend/lib/features/account/support/ticket_rules.dart`, since 2026-10-20). Both the original
chat-service (since saas-core 3ec5bda3, 2026-10-29) and the port accepted only
`^[a-zA-Z0-9_\-.:]{1,64}$`, so the bug predates the port; the 429s are the 5-per-minute limit.

## Change

- `ports/saas-chat/tickets.go`: `cleanContext` replaces the pattern. Free text up to 1000
  characters; CR, LF, tab, U+2028 and U+2029 become spaces; any other control character and
  invalid UTF-8 answer 400 `invalid_context_id` as before.
- The reviewer console renders `context_id` as text (`kyc-console` `web/js/pages/tickets.js`,
  covered by `web/xss_test.js`).
- Tests: `TestCleanContext` (table), `TestTicketFromApp` (the app's request end to end, fails before
  the fix), `TestTicketLifecycle` uses a NUL byte for its invalid case.
- `docs/ports/saas-chat.md`: a row in "Intentional changes".

## Not verified

- The app against production with the new image: needs a weft image build, a pin in saas-core and
  a release.
