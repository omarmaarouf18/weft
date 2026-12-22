# WEFT-148: a negative svcclient MaxRetries makes GET and HEAD return (nil, nil)

Issue #148, PR #156. Branch `claude/project-thread-mh7d8w`, updated from `dev` @ 6812e1b (after #129).

## Changed

- `kit/svcclient`: `Options.MaxRetries` 0 still means the default of 2; a negative value now means
  no retries (one attempt). Documented on the field.
- `kit/resilience`: the shared retry loop (`core.do`, used by `Client.Do` and `RoundTripper.RoundTrip`)
  makes at least one attempt whatever `maxRetries` it gets (`isIdempotent && c.maxRetries > 0`).
- Tests: `TestNegativeMaxRetriesMeansOneAttempt` (svcclient) and
  `TestNegativeMaxRetriesStillAttemptsOnce` (resilience, both Client and RoundTripper, GET and HEAD).
  Both fail without the fix.

## CHANGELOG text (for the owner to fold in)

- `svcclient`: a negative `MaxRetries` now means no retries (one attempt); before, GET and HEAD
  returned a nil response with a nil error. The retry loop always makes at least one attempt (#148).

## Not verified

- `govulncheck`: its database is unreachable from the agent sandbox; CI runs it.
