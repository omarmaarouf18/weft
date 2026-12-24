// Experimental: this package is not covered by the v1 compatibility promise
// (docs/COMPATIBILITY.md, section 3) and may change in any release. Drivers
// in other modules use it, so it cannot be internal.
//
// Package redact provides logging-safe redaction helpers shared by all
// services (A2). Credentials must never reach stdout log shippers:
// connection URIs routinely embed userinfo and credential-bearing query
// parameters, and device tokens are bearer-equivalent secrets.
package redact

import (
	"net/url"
	"regexp"
	"strings"
)

// sensitiveQueryParams are URL query keys whose values are replaced with
// "REDACTED" by RedactURI. Matched case-insensitively on the exact key.
var sensitiveQueryParams = map[string]bool{
	"password":      true,
	"passwd":        true,
	"pwd":           true,
	"pass":          true,
	"secret":        true,
	"secret_key":    true,
	"client_secret": true,
	"token":         true,
	"access_token":  true,
	"auth_token":    true,
	"api_key":       true,
	"apikey":        true,
	"private_key":   true,
	"session_token": true,
}

// RedactURI returns a logging-safe rendering of a connection URI: userinfo
// (username/password) is dropped and credential-bearing query parameters
// are replaced with "REDACTED". Host, port, path, and non-sensitive
// parameters (e.g. authSource, replicaSet) are preserved so the log line
// stays useful for ops triage. If the URI cannot be parsed, a fixed
// placeholder is returned — fail closed rather than log raw input that
// may itself contain credentials.
func RedactURI(rawURI string) string {
	u, err := url.Parse(rawURI)
	if err != nil || (u.Host == "" && strings.Contains(rawURI, "@")) {
		// Without a host, as in "mongodb//user:password@db", the password was
		// read as part of the path.
		return "[redacted:unparseable-uri]"
	}
	u.User = nil
	q := u.Query()
	changed := false
	for key := range q {
		if sensitiveQueryParams[strings.ToLower(key)] {
			q.Set(key, "REDACTED")
			changed = true
		}
	}
	if changed {
		u.RawQuery = q.Encode()
	}
	return u.String()
}

// PreviewToken renders a short, non-sensitive prefix of a bearer-equivalent
// token (FCM/APNs device tokens) for log correlation. The full value must
// never be logged: anyone holding it can target the device.
func PreviewToken(token string) string {
	const keep = 10
	if len(token) <= keep {
		return token
	}
	return token[:keep]
}

var (
	jwtPattern    = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)
	bearerPattern = regexp.MustCompile(`(?i)\b(bearer)\s+[A-Za-z0-9._~+/-]{16,}=*`)
)

// Tokens returns s with every signed token (a JWT, such as an access token)
// and every "Bearer ..." credential in it replaced by "[REDACTED]". The
// loggers of the kit run it on what they write: a key-based rule does not see
// a token inside a message, an error or an actor id. An opaque token on its
// own cannot be told from an id, so it is not a reason to log credentials.
func Tokens(s string) string {
	if strings.Contains(s, "eyJ") {
		s = jwtPattern.ReplaceAllString(s, "[REDACTED]")
	}
	if strings.Contains(s, "earer") || strings.Contains(s, "EARER") {
		s = bearerPattern.ReplaceAllString(s, "$1 [REDACTED]")
	}
	return s
}
