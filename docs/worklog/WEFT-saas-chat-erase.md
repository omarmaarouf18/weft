# WEFT-saas-chat-erase: delete an account's chat data (saas-core #61)

## Changed
- `ports/saas-chat`: `POST /chat/internal/account/erase` `{"user_ids": [...]}`, for the `auth-service` certificate
  only. It deletes the users' messages, their support tickets with both sides of the conversation, and the
  attachment files. saas-core's auth-service calls it 30 days after a user deletes their account; without it that
  erase stops at the chat step and is tried again every hour, so the account's other data stays too.

## Decisions
- Same body, answers and rules as saas-core's own `services/chat-service`, except that the caller is known by its
  certificate, not by `X-Internal-Token` (ADR 0010).
- Files go before messages, and messages before tickets, so a failed erase can be repeated.
- Attachment keys of the original chat-service (`tickets/<id>/<time>_<name>`) are skipped with a warning. Those files
  are on a volume this service does not mount, and kit/storage refuses such keys, which would block the erase for good.

## Questions for the owner
- None.

## Verification (literal output)
In the pull request: this file cannot contain the output for the tree it belongs to.

## Not verified
- The call from saas-core's auth-service over mTLS to the built image.
