package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
)

// TestInternalSendOnlyForListedServices: a certificate of the internal CA is
// not enough to send a notification in the product's name.
func TestInternalSendOnlyForListedServices(t *testing.T) {
	sk, err := jwt.GenerateSigningKey("k1")
	if err != nil {
		t.Fatal(err)
	}
	pub := sk.Public()
	for _, c := range []struct {
		name, callers, caller string
		want                  int
	}{
		{"unset", "", "billing", http.StatusForbidden},
		{"only separators", ",", "billing", http.StatusForbidden},
		{"another service listed", "orders", "billing", http.StatusForbidden},
		{"listed", "orders,billing", "billing", http.StatusCreated},
		{"the gateway", "billing", "gateway", http.StatusForbidden},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := map[string]string{"APP_ENV": "test", "JWT_PUBLIC_KEYS": pub.String(), "INTERNAL_CALLERS": c.callers}
			s, err := service.New("notification", service.WithGetenv(func(k string) string { return env[k] }), service.WithRegistry(obs.NewRegistry()))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Shutdown(context.Background())
			if err := setup(s, nil); err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest("POST", "/internal/notifications", strings.NewReader(`{"user_id":"u1","title":"Hi"}`))
			r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{DNSNames: []string{c.caller}}}}}
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			if w.Code != c.want {
				t.Errorf("%s = %d %s, want %d", c.caller, w.Code, w.Body, c.want)
			}
		})
	}
}
