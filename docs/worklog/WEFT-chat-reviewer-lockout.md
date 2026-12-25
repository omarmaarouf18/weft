# WEFT-chat-reviewer-lockout: a stranger's tokens must not lock reviewers out of the chat

## Changed
- `ports/saas-chat`: every reviewer check sends the end client's address to auth-service in
  `X-Console-Client-IP`. auth-service locks an address after three refused reviewer tokens; without the
  header it saw only the chat service, so three made-up tokens sent to `/chat/ws` locked all reviewers
  out of the chat for five minutes.
- `docs/ports/saas-chat.md`: describes the header.

## Decisions
- The address is the first `X-Forwarded-For` entry, which saas-core's gateway sets. A caller's own
  `X-Console-Client-IP` is used only with the `reviewer-console` certificate, so an internet client cannot
  spend another client's attempts. A value that is not an IP address is not sent.
- The matching auth-service change (accept the header from the `chat-service` certificate, keep these
  failures out of the global ceiling) is in saas-core. The two deploy in any order: an older auth-service
  ignores the header, and a newer one keys on the connection when it is absent.

## Questions for the owner
- None.

## Verification
- `TestReviewerCheckNamesTheClient` fails on the old code and passes with the change.
- `make check`: `make commit` refuses without a passing one.

## Not verified
- The saas-core staging run (`ports/saas-chat/staging/run.sh`): needs the whole saas-core stack.
