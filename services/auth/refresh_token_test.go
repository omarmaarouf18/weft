package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/httpx"
)

// unsignedToken stores a refresh token of the kind issued before refresh tokens
// were signed.
func unsignedToken(h *harness, uid, sid string) string {
	h.t.Helper()
	token, err := jwt.NewSecureToken()
	if err != nil {
		h.t.Fatal(err)
	}
	key := refreshKey(token)
	rec := refreshRecord{UserID: uid, SID: sid, Client: "web", AMR: []string{"otp"}, IssuedAt: time.Now().UnixMilli()}
	if err := h.a.kv.Set(context.Background(), key, h.a.sealRefresh(key, rec), time.Hour); err != nil {
		h.t.Fatal(err)
	}
	return token
}

// TestRefreshLeavesNothingBehind: every refresh used to leave a mark in the
// store for REFRESH_TTL, 30 days by default.
func TestRefreshLeavesNothingBehind(t *testing.T) {
	h, st := newStoreHarness(t)
	_, first, _ := h.login("email", "alice@example.com")
	token := first
	for range 5 {
		code, out := h.refresh(token)
		if code != 200 {
			t.Fatalf("refresh: %d", code)
		}
		token = out["refresh_token"].(string)
	}
	for _, key := range st.set {
		if strings.HasPrefix(key, "auth:refresh-used:") {
			t.Errorf("a refresh left %s in the store", key)
		}
	}
	// The oldest token is still recognised as used.
	if code, _ := h.refresh(first); code != 401 {
		t.Fatalf("reused token: %d, want 401", code)
	}
	if code, _ := h.refresh(token); code != 401 {
		t.Fatalf("the session after a reuse: %d, want 401", code)
	}
}

// TestUnsignedRefreshTokens: a token from before refresh tokens were signed is
// exchanged for a signed one, and its reuse still revokes the session.
func TestUnsignedRefreshTokens(t *testing.T) {
	h, _ := newStoreHarness(t)
	_, _, uid := h.login("email", "alice@example.com")
	old := unsignedToken(h, uid, "old-session")
	code, out := h.refresh(old)
	if code != 200 {
		t.Fatalf("refresh: %d", code)
	}
	next := out["refresh_token"].(string)
	if s, ok := h.a.readRefreshToken(next); !ok || s.SID != "old-session" {
		t.Fatalf("new token = %+v, %v; want a signed one of the same session", s, ok)
	}
	if code, _ := h.refresh(old); code != 401 {
		t.Fatalf("reused token: %d, want 401", code)
	}
	if code, _ := h.refresh(next); code != 401 {
		t.Fatalf("the session after a reuse: %d, want 401", code)
	}
}

// TestOnlyAUsedTokenEndsTheSession: a token without a record is not always a
// used one.
func TestOnlyAUsedTokenEndsTheSession(t *testing.T) {
	for name, c := range map[string]struct {
		token   func(a *Auth, real string, s tokenSession) string
		revoked bool
	}{
		"a used token": {func(a *Auth, _ string, s tokenSession) string { t, _ := a.newRefreshToken(s); return t }, true},
		"an expired token": {func(a *Auth, _ string, s tokenSession) string {
			s.IssuedAt, s.Expires = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Second)
			t, _ := a.newRefreshToken(s)
			return t
		}, false},
		"another session id under the tag of a real token": {func(a *Auth, real string, s tokenSession) string {
			_, mine, _ := strings.Cut(real, ".")
			_, tag, _ := strings.Cut(mine, ".")
			t := a.signRefreshToken(strings.Repeat("0", 64), s)
			return t[:strings.LastIndexByte(t, '.')+1] + tag
		}, false},
		"a tag of another key": {func(a *Auth, _ string, s tokenSession) string {
			other := &Auth{tokenMAC: a.refreshMAC}
			t, _ := other.newRefreshToken(s)
			return t
		}, false},
		"no tag": {func(a *Auth, _ string, s tokenSession) string {
			t, _ := a.newRefreshToken(s)
			return t[:strings.LastIndexByte(t, '.')+1]
		}, false},
		"nonsense": {func(*Auth, string, tokenSession) string { return "..." }, false},
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := newStoreHarness(t)
			access, refresh, _ := h.login("email", "alice@example.com")
			s, ok := h.a.readRefreshToken(refresh)
			if !ok {
				t.Fatal("the issued token is not signed")
			}
			_, other, _ := h.login("phone", "+201001234567")
			if code, _ := h.refresh(c.token(h.a, other, s)); code != 401 {
				t.Fatalf("refresh: %d, want 401", code)
			}
			want := 200
			if c.revoked {
				want = 401
			}
			if code, _ := h.do("GET", "/auth/me", access, nil); code != want {
				t.Fatalf("access token of the session afterwards: %d, want %d", code, want)
			}
		})
	}
}

// TestEndedSessionsAreNotReportedAsReuse: a client that tries once more after
// it was signed out is not a stolen token.
func TestEndedSessionsAreNotReportedAsReuse(t *testing.T) {
	for name, end := range map[string]func(h *harness, access, refresh, uid string){
		"signed out": func(h *harness, access, refresh, _ string) {
			h.do("POST", "/auth/logout", access, map[string]string{"refresh_token": refresh})
		},
		"signed out everywhere": func(h *harness, _, _, uid string) {
			if code := asService(h.srv.Config.Handler, "admin", "POST", "/internal/users/"+uid+"/revoke", ""); code != 204 {
				t.Fatalf("revoke: %d", code)
			}
		},
		"user gone": func(h *harness, _, _, _ string) { h.a.users = NewMemoryUsers() },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarnessEnv(t, map[string]string{"APP_ENV": "test", "INTERNAL_CALLERS": "admin"})
			var audit lockedBuffer
			h.a.svc.Audit = httpx.NewAuditor("auth", httpx.WithAuditOutput(&audit))
			access, refresh, uid := h.login("email", "alice@example.com")
			end(h, access, refresh, uid)
			for range 2 {
				if code, _ := h.refresh(refresh); code != 401 {
					t.Fatalf("refresh: %d, want 401", code)
				}
			}
			for _, e := range audit.events(t) {
				if e.EventType == "refresh_token_reuse" {
					t.Fatalf("reported as reuse: %+v", e)
				}
			}
		})
	}
}
