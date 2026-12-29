package otlp_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	weftotlp "github.com/omarmaarouf18/weft/drivers/otlp"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
)

// TestCollectorOutageDoesNotSlowRequests: spans are queued and sent in the
// background, so a collector that is down or hangs costs spans, never
// request time, and the log gets one line, not one per lost batch.
func TestCollectorOutageDoesNotSlowRequests(t *testing.T) {
	// More spans than the SDK queues (2048) and exports at once (512), so
	// that waiting for room in the queue would show too.
	const requests = 6000
	// The export timeout is 10s: a request that waits for the collector
	// takes far longer than this even on a loaded machine.
	const slow = time.Second

	for name, c := range map[string]struct {
		endpoint func(t *testing.T) string
		warnings int
	}{
		"refuses connections": {refusing, 1},
		"accepts and hangs":   {hanging, 0}, // the first export has not timed out yet
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureStdio(t)
			s, err := service.New("orders", service.WithGetenv(envOf(map[string]string{
				"APP_ENV": "test", "PORT": "0", "DRAIN_DELAY": "0s", "OTEL_EXPORTER_OTLP_ENDPOINT": c.endpoint(t),
			})), service.WithRegistry(obs.NewRegistry()), service.With(weftotlp.New()))
			if err != nil {
				t.Fatal(err)
			}
			s.HandleFunc("GET /orders", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
			h := s.Handler()

			var slowest time.Duration
			for range requests {
				rec := httptest.NewRecorder()
				start := time.Now()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/orders", nil))
				slowest = max(slowest, time.Since(start))
				if rec.Code != http.StatusNoContent {
					t.Fatalf("status %d", rec.Code)
				}
			}
			if slowest > slow {
				t.Errorf("the slowest request took %v with the collector down, want less than %v", slowest, slow)
			}

			// Shutdown flushes, but only for as long as it is given.
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			start := time.Now()
			_ = s.Shutdown(ctx)
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("shutdown took %v with a 1s limit", d)
			}
			out := logs()
			if n := strings.Count(out, "exporting traces failed"); n != c.warnings {
				t.Errorf("%d warnings about the collector, want %d:\n%s", n, c.warnings, out)
			}
			if n := strings.Count(out, "connection refused"); n != c.warnings {
				t.Errorf("the failure is printed %d times, want %d:\n%s", n, c.warnings, out)
			}
		})
	}
}

// refusing is the endpoint of a port nobody listens on.
func refusing(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()
	return "http://" + ln.Addr().String()
}

// hanging is the endpoint of a server that takes requests and never answers.
func hanging(t *testing.T) string {
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-done
	}))
	t.Cleanup(func() { close(done); srv.CloseClientConnections(); srv.Close() })
	return srv.URL
}

// captureStdio redirects what the process prints (the service's log and
// OpenTelemetry's default error handler) until the returned function reads it.
func captureStdio(t *testing.T) func() string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	var buf bytes.Buffer
	read := make(chan struct{})
	go func() { defer close(read); _, _ = io.Copy(&buf, r) }()
	stop := sync.OnceFunc(func() {
		os.Stdout, os.Stderr = stdout, stderr
		_ = w.Close()
		<-read
	})
	t.Cleanup(stop)
	return func() string { stop(); return buf.String() }
}
