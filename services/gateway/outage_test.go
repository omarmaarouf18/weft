package main

// Outage test: the gateway's rate limit lives in Redis, shared by every
// instance. docs/SECURITY.md: "Rate limits and lockouts: store unreachable
// or not configured -> 429". This runs the real gateway on the real Redis
// driver, kills Redis under it and checks that requests are refused before
// they reach a backend, then that the same gateway serves again when Redis
// returns. It runs when TEST_REDIS_URI points at a server (CI); the
// database is not flushed, only keys of this test's client are touched.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/drivers/redis"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
)

func TestOutageRateLimitDeniesAtTheGatewayAndRecovers(t *testing.T) {
	raw := os.Getenv("TEST_REDIS_URI")
	if raw == "" {
		t.Skip("TEST_REDIS_URI not set (CI runs this against a real Redis)")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("TEST_REDIS_URI: %v", err)
	}
	proxy := newFaultProxy(t, u.Host)
	u.Host = proxy.Addr()

	var hits atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("ok"))
	}))
	defer backend.Close()

	env := map[string]string{
		"APP_ENV": "test", "PORT": "0", "GRPC_PORT": "0",
		"REDIS_URI":          u.String(),
		"ROUTES":             "/orders/=" + backend.URL,
		"RATE_LIMIT_PER_MIN": "1000",
	}
	s, err := service.New("gateway", service.WithGetenv(func(k string) string { return env[k] }),
		service.PublicListener(), service.WithRegistry(obs.NewRegistry()),
		service.With(redis.New(redis.Required(), redis.Provide(redis.CapLimits))))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	if err := setup(s); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	get := func() *http.Response {
		resp, err := http.Get(srv.URL + "/orders/42")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}

	if r := get(); r.StatusCode != 200 {
		t.Fatalf("with Redis up: %d, want 200", r.StatusCode)
	}

	proxy.Kill()
	served := hits.Load()
	start := time.Now()
	r := get()
	if r.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("with Redis down: %d, want 429 (the limit cannot be checked, so the request is refused)", r.StatusCode)
	}
	if took := time.Since(start); took > 8*time.Second {
		t.Fatalf("refusal took %v, want a prompt answer", took)
	}
	if ra := r.Header.Get("Retry-After"); ra == "" || strings.HasPrefix(ra, "0") {
		t.Fatalf("Retry-After = %q, want a wait of at least a second", ra)
	}
	if hits.Load() != served {
		t.Fatal("the request reached a backend although the rate limit could not be checked")
	}

	// The gateway is not restarted; it serves again once Redis does.
	proxy.Start()
	deadline := time.Now().Add(15 * time.Second)
	for get().StatusCode != 200 {
		if time.Now().After(deadline) {
			t.Fatal("gateway never served again after Redis came back")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if hits.Load() != served+1 {
		t.Fatalf("backend hits = %d, want %d (only the request after recovery)", hits.Load(), served+1)
	}
}
