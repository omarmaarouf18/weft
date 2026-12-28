# WEFT-custom-roles: custom console roles in the saas-chat port

## Changed
- `ports/saas-chat`: a reviewer whose `role` is `custom` does with tickets only what the `permissions`
  of the reviewer check name: `tickets.view`, `tickets.reply` and `tickets.manage`. Without
  `tickets.reply` they cannot join the chat or be given a ticket.
- A refusal is still 403 `insufficient_role`, and now also carries `required_permission`.
- `docs/ports/saas-chat.md`: the change and its release order.

## Decisions
- The permission names and the answers match the chat-service of saas-core.
- The three levels do not read `permissions`, so they work the same with an auth-service that sends none.
- An older image counts a custom role as support, so this goes out before the first one is made.

## Questions for the owner
- none
