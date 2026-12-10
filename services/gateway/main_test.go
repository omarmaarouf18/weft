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
