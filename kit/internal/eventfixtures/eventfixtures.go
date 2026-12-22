// Package eventfixtures holds the canonical payload of each pub/sub event the
// kit produces and consumes, so the producer test (auth/jwt) and the consumer
// test (ws) check the same bytes. docs/events.md is the contract; a fixture
// changes only together with that page.
package eventfixtures

import (
	"bytes"
	_ "embed"
)

//go:embed account_suspended.json
var accountSuspended []byte

//go:embed session_revoked.json
var sessionRevoked []byte

// AccountSuspended is the "account:events" payload published when every token of
// a user is revoked: {"action":"ACCOUNT_SUSPENDED","user_id":"alice"}.
func AccountSuspended() []byte { return bytes.TrimSpace(accountSuspended) }

// SessionRevoked is the "account:events" payload published when one session is
// revoked: {"action":"SESSION_REVOKED","sid":"sid-alice"}.
func SessionRevoked() []byte { return bytes.TrimSpace(sessionRevoked) }
