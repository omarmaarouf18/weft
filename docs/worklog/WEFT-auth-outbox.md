# WEFT-auth-outbox: `users.created` is not lost when the bus or the process fails

Builds on WEFT-auth-sessions.

## Changed

- `services/auth`: a new user is stored with `created_event_due`, the note that its `users.created` event is
  still to be published. The sign-in publishes at once and removes the note. If the bus is unreachable or
  the process dies in between, a worker in every instance finds the note (every 15 s, one indexed query) and
  publishes the event.
- An event is claimed for one minute with an atomic update, so instances do not publish it together.
- `users.created` now carries the user id as message key. The payload is unchanged.
- New sparse index on `users.created_event_due`, created at start-up like the two existing ones.
- Docs: `events.md` (delivery, message key), `COMPATIBILITY.md` 2.6 (the field).

## Decisions

- The note is a field of the user document, not a separate outbox collection. One document is written
  atomically without a transaction; a collection would need one, and MongoDB has transactions only on a
  replica set, which `deploy/docker-compose.yml` is not and weft does not require.
- Delivery is at least once: if the event is published but the note cannot be removed, it is published again.
- Older versions ignore the field, so running two versions side by side and rolling back both work.

## CHANGELOG text (for the owner to fold in)

- auth: `users.created` is published even when the bus was unreachable at sign-up or the service stopped
  right after it. It can arrive late or twice; the message key is the user id.

## Not verified

- Events lost before this change are not recovered: those users have no note.
