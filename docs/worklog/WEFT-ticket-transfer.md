# WEFT-ticket-transfer: managers move a ticket to a colleague

Follows WEFT-staff-levels and saas-core's CONSOLE-TRANSFER-1 (ADR-0033).

## What changed (ports/saas-chat)

- `POST /chat/admin/tickets/transfer` (and `/admin/tickets/transfer`), for
  the console's certificate and a manager's token. It takes a mandatory
  reason, recorded as `ticket.transfer` in the admin audit.
- `Identity.Staff` checks the assignee with auth-service's
  `GET /admin/staff`, using the manager's own token.
- The previous assignee's sockets are closed, here and through
  `account:events` on other instances, because a socket keeps receiving a
  channel it once joined.

## Checks

- `TestTicketTransfer`, and `TestStoreContract` on memory and MongoDB.

## Release order

The saas-core auth-service with `GET /admin/staff` goes first; before it,
a transfer answers 503 and changes nothing.
