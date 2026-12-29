# WEFT-52: Operator state and backup guide (`docs/STATE.md`)

## Changed
- `docs/STATE.md`: added an operator guide derived from code covering where data lives (Redis
  streams/DLQ, KV revocation/auth keys, rate-limit keys, pub/sub channels, MongoDB collections,
  local encrypted files via `kit/storage`), what happens when Redis or MongoDB is lost (including
  ADR 0011 and skew between MongoDB and Redis restores), secrets and keys that are state (linking
  to existing runbooks), and verified collections/state of all five `ports/` services.
- `docs/OPERATIONS.md`: added links to `STATE.md` from the production checklist, key rotation
  section, and outage drills section.
- `docs/README.md`: added a row for `STATE.md` in the Reference documentation table.

## Decisions
- Kept `docs/STATE.md` strictly factual to what the code enforces: no invented RPO/RTO numbers or
  unverified backup commands; named standard `mongodump` and Redis persistence (AOF/RDB) only.
- Distinguished Redis being unreachable (outage) from Redis coming back empty (data loss) and
  documented the exact code-backed skew risks when restoring an older Redis snapshot (specifically
  that a preserved `jwt:store_generation` hides missing revocation markers unless deleted, and that
  missing `auth:refresh:*` records for newer signed refresh tokens trigger `usedSession` reuse
  detection).
- Noted explicitly that `drivers/redis` writes no presence or built-in lock keys and that weft
  ships no object-storage driver (only local encrypted disk storage in `kit/storage`).
- Did not touch `README.md` (root) because it is outside the allowed paths for this task.

- `docs/OPERATIONS.md` ("Checking the revocation store") said that deleting `jwt:store_generation` signs
  everyone out. That holds only with WEFT-refresh-generation (below); the section now says so, and that services not
  built on weft follow the marker only if their own code reads it.

## Questions for the owner
- The review found that `POST /auth/refresh` ignored the generation marker: after deleting
  `jwt:store_generation` an old refresh token still got a new access token. It is fixed on the branch
  `agent/WEFT-refresh-generation`. The guides describe the fixed behaviour and say what a build without the fix
  needs, so they are right whichever branch is merged first. (work stopped here? no)
- Should the root `README.md` documentation table also link to `docs/STATE.md` (left untouched to
  stay within allowed paths)? (work stopped here? no)
- For CHANGELOG: `Added: operator state and backup guide (`docs/STATE.md`) documenting where data lives across Redis, MongoDB, local file storage and the `ports/` services, failure modes, and backup guidance (#52).`

## Verification (literal output)
Key names, lifetimes, collections and indexes in the tables were compared with the code; every relative link
and anchor in `docs/STATE.md` resolves. `make check` passes (it is what lets this be committed).

## Not verified
- The Redis restore steps were not run on a real snapshot; the effect of deleting the marker and the records
  was read from the code and, for the marker, tested on the in-memory store.
