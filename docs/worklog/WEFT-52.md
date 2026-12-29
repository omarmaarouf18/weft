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
  everyone out. The review showed it does not (below), so that sentence is corrected too.

## Questions for the owner
- **Security gap in `services/auth`, not fixed here:** `refreshRevoked` (`services/auth/auth.go`) calls
  `CheckRevocation` without an issue time, so the generation marker never refuses a refresh token whose
  record survived. A scratch test: sign in, delete `jwt:store_generation`: the access token is refused, and
  `POST /auth/refresh` answers 200 with a valid new one. Passing the record's issue time makes it 401, and
  the `services/auth` tests still pass. Open an issue for it? (work stopped here? no)
- Should the root `README.md` documentation table also link to `docs/STATE.md` (left untouched to
  stay within allowed paths)? (work stopped here? no)
- For CHANGELOG: `Added: operator state and backup guide (`docs/STATE.md`) documenting where data lives across Redis, MongoDB, local file storage and the `ports/` services, failure modes, and backup guidance (#52).`

## Verification (literal output)
Key names, lifetimes, collections and indexes in the tables were compared with the code; every relative link
and anchor in `docs/STATE.md` resolves. `make check` passes (it is what lets this be committed).

## Not verified
- The Redis restore steps were not run on a real snapshot; the effect of deleting the marker and the records
  was read from the code and, for the marker, tested on the in-memory store.
