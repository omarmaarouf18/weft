package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/omarmaarouf18/weft/kit/httpx"
)

// lockedBuffer collects the auditor's JSON lines from concurrent handlers.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// events returns the security events written so far, oldest first.
func (l *lockedBuffer) events(t *testing.T) []httpx.SecurityEvent {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []httpx.SecurityEvent
	for _, line := range strings.Split(strings.TrimSpace(l.b.String()), "\n") {
		if line == "" {
			continue
		}
		var ev httpx.SecurityEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("audit line is not JSON: %q", line)
		}
		out = append(out, ev)
	}
	return out
}

// TestSecurityEventsAreAudited: each security-relevant action in auth
// writes its event (docs/SECURITY.md, "Security events"), with the user it
// concerns where there is one. Operators alert on these names.
func TestSecurityEventsAreAudited(t *testing.T) {
	h := newHarness(t)
	var out lockedBuffer
	h.a.svc.Audit = httpx.NewAuditor("auth", httpx.WithAuditOutput(&out))

	last := func(want string) httpx.SecurityEvent {
		t.Helper()
		evs := out.events(t)
		if len(evs) == 0 || evs[len(evs)-1].EventType != want {
			t.Fatalf("last security event = %+v, want %s", evs, want)
		}
		return evs[len(evs)-1]
	}

	// A wrong code.
	h.do("POST", "/auth/otp/request", "", map[string]string{"channel": "email", "destination": "ivan@example.com"})
	h.do("POST", "/auth/otp/verify", "", map[string]string{"channel": "email", "destination": "ivan@example.com", "code": "999999x"})
	if ev := last("otp_verify_failed"); ev.Detail != "email" || ev.ClientIP == "" {
		t.Errorf("otp_verify_failed = %+v, want the channel and the client address", ev)
	}
	// The code is sent in the background. Wait for it and drop it, so the
	// sign-in below reads the code it requests and not this stale one.
	h.cap.code(t, "ivan@example.com")
	h.cap.mu.Lock()
	delete(h.cap.codes, "ivan@example.com")
	h.cap.mu.Unlock()

	// A sign-in.
	_, refresh, uid := h.login("email", "ivan@example.com")
	if ev := last("login_success"); ev.ActorID != uid {
		t.Errorf("login_success actor = %q, want %s", ev.ActorID, uid)
	}

	// A refresh token used twice.
	h.do("POST", "/auth/refresh", "", map[string]string{"refresh_token": refresh})
	h.do("POST", "/auth/refresh", "", map[string]string{"refresh_token": refresh})
	last("refresh_token_reuse")

	// Logout.
	access2, refresh2, _ := h.login("email", "ivan@example.com")
	h.do("POST", "/auth/logout", access2, map[string]string{"refresh_token": refresh2})
	if ev := last("logout"); ev.ActorID != uid {
		t.Errorf("logout actor = %q, want %s", ev.ActorID, uid)
	}

	// Role change and sign-out everywhere, by another service.
	h.do("POST", "/internal/users/"+uid+"/role", "", map[string]string{"role": "admin"})
	if ev := last("role_changed"); ev.ActorID != uid || ev.Detail != "admin" {
		t.Errorf("role_changed = %+v, want the user and the new role", ev)
	}
	h.do("POST", "/internal/users/"+uid+"/revoke", "", nil)
	if ev := last("user_revoked"); ev.ActorID != uid {
		t.Errorf("user_revoked actor = %q, want %s", ev.ActorID, uid)
	}

	// Too many code requests for one address.
	for i := 0; i < 6; i++ {
		h.do("POST", "/auth/otp/request", "", map[string]string{"channel": "email", "destination": "judy@example.com"})
	}
	last("otp_rate_limited")

	// No event carries a code, a token or a destination address.
	for _, ev := range out.events(t) {
		b, _ := json.Marshal(ev)
		for _, leak := range []string{"@example.com", refresh, refresh2, access2} {
			if strings.Contains(string(b), leak) {
				t.Fatalf("security event %s carries %q", b, leak)
			}
		}
	}
}
