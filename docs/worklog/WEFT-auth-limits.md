# WEFT-auth-limits: limits on code verification, and the token issuer

Branch `claude/auth-limits`, on top of `claude/service-trust` (PR #185).

## Changed

- `services/auth`: `/auth/otp/verify` is limited per client address over all destinations (60 codes in 15
  minutes, 429 `rate_limited`), next to the existing lockout and budget per destination.
- `services/auth`: `OTP_TTL` above 15 minutes (or 0) and `OTP_MAX_ATTEMPTS` outside 1 to 10 stop the service at
  start-up.
- `services/auth` and `Service.TokenVerifier` read the optional `JWT_ISSUER`: written to and required in the
  `iss` claim. `jwt.Options.Issuer` existed, but nothing set it.
- Tests: `services/auth/limits_test.go`, `TestTokenVerifierFromEnv` in `kit/service`.

## Decisions

- 60 codes per address is twice what the address may request, so people behind one carrier address are not
  refused before the request limit already stops them.
- `JWT_ISSUER` is optional: requiring it would refuse the tokens of every deployment at the upgrade.

## CHANGELOG text (for the owner to fold in)

- **Upgrade:** auth refuses to start with `OTP_TTL` above `15m` or `OTP_MAX_ATTEMPTS` above 10.
- `/auth/otp/verify` is also limited per client address.
- `JWT_ISSUER` (optional) binds access tokens to one environment.

## Questions for the owner

- None (work stopped: no).

## Not verified

- An audience claim (`aud`) is not added: tokens already carry `client`, and no service checks it.
