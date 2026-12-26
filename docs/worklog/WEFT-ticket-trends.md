# WEFT-ticket-trends: ticket figures for the console overview

## Changed
- `ports/saas-chat`: `GET /chat/internal/overview-stats` also returns the tickets opened and
  resolved in the last seven days and in the seven before (`tickets_7d`, `tickets_prev_7d`,
  `resolved_7d`, `resolved_prev_7d`), the average minutes until a ticket was resolved
  (`resolve_minutes_7d`, `resolve_minutes_prev_7d`) and how long the oldest ticket has waited for
  someone to take it (`oldest_waiting_minutes`). `open_tickets` and `assigned_tickets` are unchanged.

## Decisions
- The names match the chat-service of saas-core, whose user-service reads them.
- A figure that does not exist, such as the average of no tickets, is left out rather than sent as 0.
- If the new queries fail, the error is logged and the two counts are still served.

## Questions for the owner
- none
