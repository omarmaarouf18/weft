package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
)

// TestForgedRefreshRecordIsRefused: every service shares the key-value store,
// so one that is compromised can write any record there. It must not get a
// token for a user of its choice.
func TestForgedRefreshRecordIsRefused(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	_, attackerToken, attackerID := h.login("email", "attacker@example.com")
	_, _, victimID := h.login("email", "victim@example.com")
	stored, err := h.a.kv.Get(ctx, refreshKey(attackerToken))
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := json.Marshal(refreshRecord{UserID: victimID, SID: "sid", Client: "web", AMR: []string{"otp"}, IssuedAt: time.Now().UnixMilli()})

	refused := func(name, token, record string) {
		t.Helper()
		if err := h.a.kv.Set(ctx, refreshKey(token), record, time.Hour); err != nil {
			t.Fatal(err)
		}
		if st, out := h.do("POST", "/auth/refresh", "", map[string]string{"refresh_token": token}); st != http.StatusUnauthorized || out["access_token"] != nil {
			t.Errorf("%s: %d %v, want 401", name, st, out)
		}
	}
	refused("a record without a signature", "forged-1", string(plain))
	refused("a real record with the user replaced", "forged-2", strings.Replace(stored, attackerID, victimID, 1))
	refused("the attacker's own record with the user replaced in place", attackerToken, strings.Replace(stored, attackerID, victimID, 1))
	refused("a real record copied to another token", "forged-3", stored)

	// The record auth wrote still works.
	if err := h.a.kv.Set(ctx, refreshKey(attackerToken), stored, time.Hour); err != nil {
		t.Fatal(err)
	}
	if st, _ := h.do("POST", "/auth/refresh", "", map[string]string{"refresh_token": attackerToken}); st != http.StatusOK {
		t.Fatalf("the record auth wrote: %d, want 200", st)
	}
}

// asService sends a request that arrived over mutual TLS from the service
// named by its certificate.
func asService(h http.Handler, name, method, path, body string) int {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{DNSNames: []string{name}}}}}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

// TestInternalUsersOnlyForListedServices: a certificate of the internal CA is
// not enough to change a role or end a session.
func TestInternalUsersOnlyForListedServices(t *testing.T) {
	for _, c := range []struct {
		name, callers string
		allowed       bool
	}{
		{"unset", "", false},
		{"only separators", " , ", false},
		{"another service listed", "support", false},
		{"listed", "support, billing", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarnessEnv(t, map[string]string{"APP_ENV": "test", "INTERNAL_CALLERS": c.callers})
			_, _, uid := h.login("email", "member@example.com")
			srv := h.srv.Config.Handler
			for _, r := range []struct {
				method, path, body string
				ok                 int
			}{
				{"GET", "/internal/users/" + uid, "", 200},
				{"POST", "/internal/users/" + uid + "/role", `{"role":"admin"}`, 204},
				{"POST", "/internal/users/" + uid + "/revoke", "", 204},
			} {
				want := http.StatusForbidden
				if c.allowed {
					want = r.ok
				}
				if got := asService(srv, "billing", r.method, r.path, r.body); got != want {
					t.Errorf("%s %s = %d, want %d", r.method, r.path, got, want)
				}
				if got := asService(srv, "gateway", r.method, r.path, r.body); got != http.StatusForbidden {
					t.Errorf("gateway %s %s = %d, want 403", r.method, r.path, got)
				}
			}
			u, err := h.a.users.Get(context.Background(), uid)
			if err != nil {
				t.Fatal(err)
			}
			if (u.Role == "admin") != c.allowed {
				t.Errorf("role is %q", u.Role)
			}
			if got := asService(srv, "billing", "GET", "/internal/jwks", ""); h.a.signing != nil && got != http.StatusOK {
				t.Errorf("the public keys = %d, want 200 for every service", got)
			}
		})
	}
}

// TestInternalCallersRefusesTheGateway: it carries public traffic.
func TestInternalCallersRefusesTheGateway(t *testing.T) {
	env := map[string]string{"APP_ENV": "test", "INTERNAL_CALLERS": "billing,gateway"}
	s, err := service.New("auth", service.WithGetenv(func(k string) string { return env[k] }), service.WithRegistry(obs.NewRegistry()))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	if _, err := build(s, nil); err == nil || !strings.Contains(err.Error(), "INTERNAL_CALLERS") {
		t.Fatalf("build = %v, want an INTERNAL_CALLERS error", err)
	}
}
