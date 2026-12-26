# DOCS-AUDIT-1: documentation against the code

## Changed
- `docs/README.md`: the Ports row lists all five port reports, not only saas-chat.
- `docs/ports/saas-chat.md`: production has run image `sha-b1088a1` since 2026-12-26; the soak table
  is now the record of `sha-c01e05a`.

## Questions for the owner
- `AI_CONTEXT.md` still says the only production run is on `sha-c01e05a`. Fold in the new image at
  merge time (work stopped here? no).

## Checked without a change
- Every variable the kit, drivers and ready services read is in `docs/configuration.md`, and every
  variable there is read by the code. Relative links resolve. The workflows and `make` targets the
  docs name exist.

## Not verified
- The production VM itself: the image and dates come from the deploy repository's history and its
  successful deploy run.
