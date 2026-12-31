# WEFT-docs-refresh: shared docs up to 2026-12-29

## Changed
- `CHANGELOG.md`: the v1.0.0 section now has the work merged from 2026-12-24 to 2026-12-29, and says that refresh
  tokens from before the release stop working.
- `AI_CONTEXT.md`: state, the production image of saas-chat, known gaps that are closed.
- `docs/COMPATIBILITY.md`: the metric and log field list is pinned (#22).
- `docs/UPGRADING.md`: section 5 said that refresh tokens survive the cutover; auth refuses unsigned records.
- `docs/ports/saas-chat.md`: production runs `sha-02299f5`.

## Decisions
- The owner asked for all documentation to be updated, so `AI_CONTEXT.md` and `CHANGELOG.md` are edited here and not
  folded in later.
- Worklogs are kept as written.

## Questions for the owner
- The plaintext rule for Redis and MongoDB (WEFT-framework-security) is in the changelog as merged; it still waits
  for your confirmation. (work stopped here? no)

## Verification (literal output)
`make check` passes (it is what lets this be committed). Relative links in the changed files resolve.

## Not verified
- The production VM: the image and dates come from the deploy repository's history and its successful runs.
