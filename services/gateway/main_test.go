package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
)

func TestGateway(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Seen-Path", r.URL.Path)
		w.Header().Set("X-Seen-Gateway", r.Header.Get("X-Gateway-Secret"))
		w.Header().Set("X-Seen-Internal", r.Header.Get("X-Internal-Token"))
		w.Header().Set("X-Seen-XFF", r.Header.Get("X-Forwarded-For"))
		w.Header().Set("X-Seen-RID", r.Header.Get("X-Request-ID"))
		_, _ = io.WriteString(w, "ok")
	}))
	defer backend.Close()
	env := map[string]string{
		"APP_ENV":      "test",
		"API_PREFIX":   "/api/v1",
		"ROUTES":       "/orders/=" + backend.URL + ",/orders/admin/=" + backend.URL + "/admin",
		"CORS_ORIGINS": "https://app.example.com", "RATE_LIMIT_PER_MIN": "8",
	}
	s, err := service.New("gateway", service.WithGetenv(func(k string) string { return env[k] }), service.PublicListener(), service.WithRegistry(obs.NewRegistry()))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	if err := setup(s); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	get := func(path string, hdr ...string) *http.Response {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}

	r := get("/api/v1/orders/42", "X-Internal-Token", "forged", "X-Gateway-Secret", "forged", "X-Forwarded-For", "6.6.6.6", "X-Request-ID", "rid-9")
	if r.StatusCode != 200 || r.Header.Get("X-Seen-Path") != "/orders/42" {
		t.Fatalf("route: %d path=%s", r.StatusCode, r.Header.Get("X-Seen-Path"))
	}
	if r.Header.Get("X-Seen-Internal") != "" || r.Header.Get("X-Seen-Gateway") != "" {
		t.Fatalf("forged legacy headers reached the backend: internal=%q gateway=%q", r.Header.Get("X-Seen-Internal"), r.Header.Get("X-Seen-Gateway"))
	}
	if xff := r.Header.Get("X-Seen-XFF"); xff == "6.6.6.6" || xff == "" {
		t.Fatalf("X-Forwarded-For from an untrusted client must be replaced, got %q", xff)
	}
	if r.Header.Get("X-Seen-RID") != "rid-9" {
		t.Fatal("request id must be forwarded")
	}
	if r := get("/api/v1/orders"); r.StatusCode != 200 || r.Header.Get("X-Seen-Path") != "/orders" {
		t.Fatalf("prefix without trailing slash: %d path=%s", r.StatusCode, r.Header.Get("X-Seen-Path"))
	}
	if r := get("/api/v1/ordersX"); r.StatusCode != 404 {
		t.Fatalf("a longer name must not match the prefix: %d", r.StatusCode)
	}
	if r := get("/api/v1/orders/admin/x"); r.Header.Get("X-Seen-Path") != "/admin/orders/admin/x" {
		t.Fatalf("longest prefix wins: %s", r.Header.Get("X-Seen-Path"))
	}
	for _, p := range []string{"/api/v1/orders/internal/x", "/api/v1/orders/%2e%2e/internal", "/orders/42", "/api/v1/nope/"} {
		if r := get(p); r.StatusCode != 404 {
			t.Fatalf("%s: %d, want 404", p, r.StatusCode)
		}
	}

	// CORS
	req, _ := http.NewRequest("OPTIONS", srv.URL+"/api/v1/orders/1", nil)
	req.Header.Set("Origin", "https://app.example.com")
	req.Header.Set("Access-Control-Request-Method", "POST")
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 204 || resp.Header.Get("Access-Control-Allow-Origin") != "https://app.example.com" {
		t.Fatalf("preflight: %d %v", resp.StatusCode, resp.Header)
	}
	req.Header.Set("Origin", "https://evil.example")
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("foreign preflight: %d", resp.StatusCode)
	}

	// Rate limit: 8 per minute per IP (some were used above).
	limited := false
	for i := 0; i < 10; i++ {
		if get("/api/v1/orders/1").StatusCode == 429 {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("rate limit never applied")
	}
	// Liveness is the gateway's own; metrics never reach the internet.
	if r := get("/healthz"); r.StatusCode != 200 || r.Header.Get("X-Seen-Path") != "" {
		t.Fatalf("healthz: %d", r.StatusCode)
	}
	if r := get("/metrics"); r.StatusCode == 200 {
		t.Fatal("/metrics must not be public on the gateway")
	}
}

func TestParseRoutes(t *testing.T) {
	for _, bad := range []string{"", "orders=http://x", "/orders/=ftp://x", "/internal/=http://x", "/orders/=http://"} {
		if _, err := ParseRoutes(bad); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
	rs, err := ParseRoutes("/a/=http://a:1, /a/b/=http://b:2")
	if err != nil || rs[0].Prefix != "/a/b/" {
		t.Fatalf("%v %v", rs, err)
	}
	if !strings.HasPrefix(rs[1].Target.String(), "http://a:1") {
		t.Fatal(rs[1].Target)
	}
}

func TestParseTrustedProxies(t *testing.T) {
	for _, bad := range []string{"10.0.0.0/33", "caddy", "10.0.0.1/", "10.0.0", "fe80::1%eth0", "::ffff:10.0.0.0/8"} {
		if _, err := ParseTrustedProxies([]string{bad}); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
	ps, err := ParseTrustedProxies([]string{"10.0.0.0/8", " 172.16.5.4/12 ", "192.168.1.7", "::1", "fd00::/8", "::ffff:10.1.2.3", ""})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.1.7/32", "::1/128", "fd00::/8", "10.1.2.3/32"}
	if len(ps) != len(want) {
		t.Fatalf("got %v", ps)
	}
	for i, p := range ps {
		if p.String() != want[i] {
			t.Errorf("entry %d: got %s, want %s", i, p, want[i])
		}
	}
}

func TestSetupRejectsBadTrustedProxies(t *testing.T) {
	env := map[string]string{"APP_ENV": "test", "ROUTES": "/orders/=http://orders:8080", "TRUSTED_PROXIES": "10.0.0.0/8,caddy"}
	s, err := service.New("gateway", service.WithGetenv(func(k string) string { return env[k] }), service.PublicListener(), service.WithRegistry(obs.NewRegistry()))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	if err := setup(s); err == nil || !strings.Contains(err.Error(), "TRUSTED_PROXIES") {
		t.Fatalf("an invalid TRUSTED_PROXIES entry must fail startup, got %v", err)
	}
}

func TestClientIPTrustedProxies(t *testing.T) {
	trusted, err := ParseTrustedProxies([]string{"10.0.0.0/8", "172.16.0.0/12", "192.168.1.7", "fd00::/8"})
	if err != nil {
		t.Fatal(err)
	}
	g := &Gateway{trusted: trusted}
	cases := []struct {
		remote, xff, want string
	}{
		{"10.3.2.1:5000", "203.0.113.9", "203.0.113.9"},                 // inside a /8
		{"172.31.255.254:5000", "203.0.113.9, 10.0.0.1", "203.0.113.9"}, // edge of a /12
		{"172.32.0.1:5000", "203.0.113.9", "172.32.0.1"},                // just outside the /12
		{"192.168.1.7:5000", "203.0.113.9", "203.0.113.9"},              // exact IP
		{"192.168.1.8:5000", "203.0.113.9", "192.168.1.8"},              // neighbour of the exact IP
		{"[fd00::5]:5000", "2001:db8::1", "2001:db8::1"},                // IPv6 range
		{"[::ffff:10.0.0.9]:5000", "203.0.113.9", "203.0.113.9"},        // IPv4-mapped peer
		{"8.8.8.8:5000", "203.0.113.9", "8.8.8.8"},                      // untrusted peer: header ignored
		{"10.0.0.2:5000", "not-an-ip", "10.0.0.2"},                      // trusted but garbage header
		{"10.0.0.2:5000", "", "10.0.0.2"},                               // trusted, no header
		// A proxy that appends leaves what the client wrote on the left.
		{"10.0.0.2:5000", "198.51.100.66, 203.0.113.9", "203.0.113.9"},
		{"10.0.0.2:5000", "198.51.100.66, 203.0.113.9, 172.16.0.4, 192.168.1.7", "203.0.113.9"}, // a chain of proxies
		{"10.0.0.2:5000", "not-an-ip, 203.0.113.9", "203.0.113.9"},                              // nothing left of the client is read
		{"10.0.0.2:5000", "203.0.113.9, not-an-ip", "10.0.0.2"},                                 // a proxy reported garbage
		{"10.0.0.2:5000", "203.0.113.9, garbage, 10.0.0.1", "10.0.0.2"},
		{"10.0.0.2:5000", "203.0.113.9, ", "10.0.0.2"},
		{"10.0.0.2:5000", "fe80::1%made-up", "10.0.0.2"},                 // zones are free text
		{"10.0.0.2:5000", "10.0.0.7, 10.0.0.1", "10.0.0.7"},              // every entry trusted: the farthest
		{"10.0.0.2:5000", "203.0.113.9, ::ffff:10.0.0.1", "203.0.113.9"}, // IPv4-mapped hop
		{"10.0.0.2:5000", "::ffff:203.0.113.9", "203.0.113.9"},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.remote
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if got := g.clientIP(r); got != c.want {
			t.Errorf("remote=%s xff=%q: got %s, want %s", c.remote, c.xff, got, c.want)
		}
	}
	// Some proxies add a second header line instead of extending the first.
	lines := httptest.NewRequest("GET", "/", nil)
	lines.RemoteAddr = "10.0.0.2:5000"
	lines.Header.Add("X-Forwarded-For", "198.51.100.66")
	lines.Header.Add("X-Forwarded-For", "203.0.113.9, 10.0.0.1")
	if got := g.clientIP(lines); got != "203.0.113.9" {
		t.Errorf("repeated header lines: got %s, want 203.0.113.9", got)
	}
	if got := (&Gateway{}).clientIP(&http.Request{RemoteAddr: "10.0.0.2:1", Header: http.Header{"X-Forwarded-For": {"1.2.3.4"}}}); got != "10.0.0.2" {
		t.Errorf("no TRUSTED_PROXIES must trust nobody, got %s", got)
	}
}
