# WEFT-service-trust: signed refresh records, and named callers on auth and notification

Branch `claude/project-thread-5lr14i`, on top of `claude/auth-outbox` (PR #183), which rewrites the same
refresh handler.

## Changed

- `services/auth`: the refresh record in the shared key-value store carries an HMAC (new JSON field `h`)
  made with a key derived from `OTP_KEY` and bound to the record's own key. `/auth/refresh` answers 401 for a
  record without a valid one.
- `services/auth`: `/internal/users/{id}`, `/revoke` and `/role` admit only the certificate names in the new
  `INTERNAL_CALLERS`. `/internal/jwks` stays open to every service (public keys).
- `services/notification`: the same variable for `POST /internal/notifications`.
- Naming the gateway in `INTERNAL_CALLERS` stops the service at start-up.
- `examples/orders`: the internal route reads `INTERNAL_CALLERS` (default `billing`) instead of naming no one.
- The mTLS overlay lists the smoke test's peer, and `scripts/smoke.sh` checks that a service that is not
  listed gets 403.
- Tests: `services/auth/trust_test.go`, `services/notification/trust_test.go`; the golden refresh record is
  regenerated on purpose; the `OTP_KEY` runbook test covers refresh tokens.

## Decisions

- Chosen by the owner: signed records and a mandatory list, rather than an optional list or a separate
  Redis for auth.
- Unset, `INTERNAL_CALLERS` admits no other service and logs a warning outside dev. The service still
  starts, so a deployment where nobody calls these routes needs no new setting.
- Unsigned records are refused rather than migrated: accepting them would accept a forged one.
- The golden refresh record changes, which `docs/COMPATIBILITY.md` reserves for the owner: it follows from
  the choice above, and no v1.0 is tagged yet. An older instance still reads a signed record (it ignores
  `h`), so a rollback keeps sessions.
- No new kit API. A shared helper belongs with issue #146.

## Upgrade effects

- Everyone signs in once more after the upgrade, when their access token expires.
- Rotating `OTP_KEY` now also ends refresh tokens (docs/OPERATIONS.md is updated).
- A service that calls these routes gets 403 until it is listed.

## CHANGELOG text (for the owner to fold in)

- **Upgrade:** auth and notification admit only the services named in `INTERNAL_CALLERS` on
  `/internal/users/` and `/internal/notifications` (was: any service of the internal CA).
- **Upgrade:** auth signs stored refresh records. Refresh tokens issued before this release are refused, so
  users sign in once more.

## Questions for the owner

- None (work stopped: no).

## Not verified

- A service that can write the shared Redis can still delete revocation markers, or publish on
  `notifications.send`. Per-service Redis users (ACL) are the next step and are not part of this change.
