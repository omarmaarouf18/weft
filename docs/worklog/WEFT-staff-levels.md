# WEFT-staff-levels: console staff levels in the saas-chat port

## Changed
- `ports/saas-chat`: a reviewer carries a staff level from auth-service's `role`. Support resolves only
  its own tickets; managers and admins resolve any. A refusal is 403 `insufficient_role` and a
  `REVIEWER_ACTION_DENIED` audit event.
- `ports/saas-chat`: `admin-audit` accepts a repeated `actor_id`, which saas-core's auth-service uses to
  show a manager their own and support's actions.
- `docs/ports/saas-chat.md`: the change and its release order.

## Decisions
- A missing or unknown `role` is support, the lowest level, as in saas-core ADR-0033. The chat therefore
  goes out after the auth-service that sends `role`.
- 403 and not 404 for another reviewer's ticket: every reviewer already sees all tickets in the list.
- The other saas-core ports (auth, user, notification, gateway) do not run in production and are not
  changed. They need ADR-0033 before they replace the originals.

## Questions for the owner
- none
