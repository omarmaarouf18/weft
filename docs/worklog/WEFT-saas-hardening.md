# WEFT-saas-hardening: amounts, one-time codes, e-mail change, courier positions, circuit breaker

Branch `claude/project-thread-5lr14i`, on top of PR #178 (it edits the same limiter code in `ports/saas-auth`).

## Changed

- `ports/saas-user`: `models.ValidAmount`; every wallet operation in the store refuses a negative, infinite
  or NaN amount before it touches a document. Automatic dispatch checks the proposed transport price
  against the computed trip price, and accepting a stored proposal checks it again
  (400 `invalid_proposed_price`).
- `ports/saas-user` `GET /users/employees/available`: customers get rounded positions without identities.
- `ports/saas-auth`: wrong one-time codes have their own counter that a successful password does not
  clear, and each address has a failure ceiling (50 in 15 minutes) that no success clears.
- `ports/saas-auth` `POST /auth/email-change/request`: requires `password`; the old address is notified at
  the request and at completion.
- `kit/resilience`: a request its own caller cancelled is neither a failure nor a success for the
  breaker and is not retried. Deadlines and 5xx still count. No exported identifier changed.
- Tests: `amount_guard_test.go`, `price_and_location_security_test.go`,
  `account_takeover_security_test.go`, `email_change_notice_test.go`, `caller_cancel_test.go`.

## Decisions

- Zero stays a valid amount: free services exist.
- The positions keep their JSON shape so the customer map keeps working.
- The notice to the old address does not block the change: a dead mailbox is a common reason to change it.

## CHANGELOG text (for the owner to fold in)

- saas-user: negative and non-finite amounts are refused everywhere; customers see approximate courier
  positions without identities.
- saas-auth: **client change:** `/auth/email-change/request` needs the current `password`. One-time-code
  failures are counted on their own and per address.
- kit: requests cancelled by the caller no longer open the circuit breaker in `kit/resilience`.

## Questions for the owner

- The client app must send `password` before this is deployed (work stopped: no).

## Not verified

- The saas-core client against the changed e-mail request, and the notice through the real Resend API.
