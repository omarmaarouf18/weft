package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/omarmaarouf18/weft/kit/config"
)

func newConfigEnv(vars map[string]string) *config.Env {
	cfg := map[string]string{"APP_ENV": "test"}
	for k, v := range vars {
		cfg[k] = v
	}
	return config.New(func(k string) string { return cfg[k] })
}

func TestClientIP(t *testing.T) {
	trusted, err := parseTrustedProxies([]string{"127.0.0.1", "::1", "172.16.0.0/12", "10.0.0.0/8", " "})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, remote, xff, want string
	}{
		{"direct client", "203.0.113.5:4000", "", "203.0.113.5"},
		{"direct client forging XFF", "203.0.113.5:4000", "1.2.3.4", "203.0.113.5"},
		{"trusted loopback, no XFF", "127.0.0.1:1234", "", "127.0.0.1"},
		{"trusted loopback with XFF", "127.0.0.1:1234", "198.51.100.9", "198.51.100.9"},
		{"trusted IPv6 loopback", "[::1]:1234", "198.51.100.9", "198.51.100.9"},
		{"trusted CIDR 172.16/12", "172.20.0.3:1234", "198.51.100.9, 172.20.0.3", "198.51.100.9"},
		{"trusted CIDR 10/8", "10.1.2.3:80", "198.51.100.9", "198.51.100.9"},
		{"just outside 172.16/12", "172.32.0.3:80", "198.51.100.9", "172.32.0.3"},
		{"trusted with garbage XFF", "10.1.2.3:80", "not-an-ip", "10.1.2.3"},
		{"appending proxy keeps the client's own entry", "10.1.2.3:80", "1.2.3.4, 198.51.100.9", "198.51.100.9"},
		{"nothing left of the client is read", "10.1.2.3:80", ", 1.2.3.4", "1.2.3.4"},
		{"garbage reported by a proxy", "10.1.2.3:80", "1.2.3.4, not-an-ip", "10.1.2.3"},
		{"zone", "10.1.2.3:80", "fe80::1%made-up", "10.1.2.3"},
		{"every entry trusted", "10.1.2.3:80", "10.0.0.7, 172.20.0.3", "10.0.0.7"},
		{"IPv6 client", "[2001:db8::1]:443", "", "2001:db8::1"},
		{"IPv4-mapped peer", "[::ffff:10.1.2.3]:80", "198.51.100.9", "198.51.100.9"},
		{"IPv6 XFF from trusted", "10.1.2.3:80", "2001:db8::7", "2001:db8::7"},
		{"no port", "203.0.113.5", "", "203.0.113.5"},
	} {
		r := &http.Request{RemoteAddr: c.remote, Header: http.Header{}}
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if got := trusted.clientIP(r); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	// Some proxies add a second header line instead of extending the first.
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.1.2.3:80"
	r.Header.Add("X-Forwarded-For", "1.2.3.4")
	r.Header.Add("X-Forwarded-For", "198.51.100.9, 172.20.0.3")
	if got := trusted.clientIP(r); got != "198.51.100.9" {
		t.Errorf("repeated header lines: %q", got)
	}
	// With nobody trusted, X-Forwarded-For is never read.
	r = httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "127.0.0.1:1"
	r.Header.Set("X-Forwarded-For", "1.2.3.4")
	if got := (trustedProxies)(nil).clientIP(r); got != "127.0.0.1" {
		t.Errorf("empty trust list: %q", got)
	}
}

func TestParseTrustedProxiesRejectsGarbage(t *testing.T) {
	for _, bad := range []string{"nope", "10.0.0.0/99", "1.2.3", "10.0.0.0/"} {
		if _, err := parseTrustedProxies([]string{bad}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
