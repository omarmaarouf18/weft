# WEFT-144: TRUSTED_PROXIES accepts CIDR ranges

## Changed
- services/gateway: `TRUSTED_PROXIES` entries are parsed at startup by `ParseTrustedProxies`
  into `netip.Prefix` values. A single IP becomes a /32 (or /128); a CIDR range such as
  `10.0.0.0/8` or `172.16.0.0/12` trusts every peer inside it. Before, entries were compared
  with `==` against the peer address, so a range was never trusted and every user behind
  Caddy shared the proxy's rate-limit bucket.
- An entry that is neither an IP nor a CIDR range (`caddy`, `10.0.0.0/33`, a zoned address)
  fails startup instead of silently trusting nobody.
- IPv4-mapped IPv6 peers (`::ffff:10.0.0.9`) match IPv4 ranges.
- docs/configuration.md: the variable now documents ranges and the startup check.

## Decisions
- Kept the same "first X-Forwarded-For entry" rule; only the trust check changed.

## Verification (literal output)
gate stamp written for tree dd8cfacf8727
GATE PASSED

## Not verified
- govulncheck: vulnerability database unreachable from this sandbox; CI checks it.
