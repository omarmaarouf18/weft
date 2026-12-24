package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
)

// The lockout is per destination: without a limit per client, one address
// could try a few codes for each of any number of people.
func TestVerifyIsLimitedPerClientAddress(t *testing.T) {
	h := newHarness(t)
	verify := func(i int, ip string) (int, string) {
		st, out := h.do("POST", "/auth/otp/verify", "", map[string]string{
			"channel": "email", "destination": fmt.Sprintf("user%d@example.com", i), "code": "123456",
		}, "X-Forwarded-For", ip)
		code, _ := out["code"].(string)
		return st, code
	}
	for i := 0; i < 60; i++ {
		if st, code := verify(i, "203.0.113.7"); st != 401 {
			t.Fatalf("try %d: %d %s, want 401", i+1, st, code)
		}
	}
	if st, code := verify(60, "203.0.113.7"); st != 429 || code != "rate_limited" {
		t.Fatalf("try 61 = %d %s, want 429 rate_limited", st, code)
	}
	if st, _ := verify(61, "203.0.113.8"); st != 401 {
		t.Fatalf("another address = %d, want 401", st)
	}
}

func TestOTPLimitsCannotBeTurnedOff(t *testing.T) {
	for _, c := range []struct {
		name, value string
		ok          bool
	}{
		{"OTP_TTL", "15m", true}, {"OTP_TTL", "16m", false}, {"OTP_TTL", "0s", false}, {"OTP_TTL", "-5m", false},
		{"OTP_MAX_ATTEMPTS", "1", true}, {"OTP_MAX_ATTEMPTS", "10", true}, {"OTP_MAX_ATTEMPTS", "11", false}, {"OTP_MAX_ATTEMPTS", "0", false},
	} {
		env := map[string]string{"APP_ENV": "test", c.name: c.value}
		s, err := service.New("auth", service.WithGetenv(func(k string) string { return env[k] }), service.WithRegistry(obs.NewRegistry()))
		if err != nil {
			t.Fatal(err)
		}
		_, err = build(s, nil)
		if c.ok && err != nil || !c.ok && (err == nil || !strings.Contains(err.Error(), c.name)) {
			t.Errorf("%s=%s: err = %v, want accepted %v", c.name, c.value, err, c.ok)
		}
		_ = s.Shutdown(t.Context())
	}
}

// With JWT_ISSUER the tokens carry it and one of another environment, signed
// with the same key, is refused.
func TestIssuerIsWrittenAndRequired(t *testing.T) {
	keys := "k1:" + strings.Repeat("A", 42) + "E=" // one key shared by mistake
	mk := func(iss string) *harness {
		return newHarnessEnv(t, map[string]string{"APP_ENV": "test", "JWT_SIGNING_KEYS": keys, "JWT_ISSUER": iss})
	}
	staging, production := mk("https://auth.staging.test"), mk("https://auth.test")
	access, _, _ := staging.login("email", "user@example.com")
	if st, _ := staging.do("GET", "/auth/me", access, nil); st != 200 {
		t.Fatalf("own token = %d, want 200", st)
	}
	if _, err := mk("https://auth.staging.test").a.jwt.Verify(t.Context(), access); err != nil {
		t.Fatalf("another instance of the same issuer: %v", err)
	}
	if _, err := production.a.jwt.Verify(t.Context(), access); err == nil {
		t.Fatal("a token of another issuer was accepted")
	}
}
