package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"

	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
)

func proxyOneRoute(t testing.TB) http.Handler {
	t.Helper()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(backend.Close)
	env := map[string]string{"APP_ENV": "test", "ROUTES": "/orders/=" + backend.URL, "RATE_LIMIT_PER_MIN": "1000000000"}
	s, err := service.New("gateway", service.WithGetenv(func(k string) string { return env[k] }), service.PublicListener(), service.WithRegistry(obs.NewRegistry()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	if err := setup(s); err != nil {
		t.Fatal(err)
	}
	return s.Handler()
}

// Every proxied response used to cost a new 32 KiB copy buffer.
func TestProxyReusesCopyBuffers(t *testing.T) {
	h := proxyOneRoute(t)
	call := func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/orders", nil))
		if rec.Code != http.StatusOK || rec.Body.String() != `{"ok":true}` {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
	}
	call() // connect
	const n = 200
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range n {
		call()
	}
	runtime.ReadMemStats(&after)
	if per := (after.TotalAlloc - before.TotalAlloc) / n; per >= 32<<10 {
		t.Fatalf("%d bytes allocated per proxied response, want less than one copy buffer (32 KiB)", per)
	}
}

func BenchmarkProxy(b *testing.B) {
	h := proxyOneRoute(b)
	b.ReportAllocs()
	for b.Loop() {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/orders", nil))
	}
}
