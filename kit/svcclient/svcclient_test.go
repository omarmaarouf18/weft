package svcclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/httpx"
)

func TestHeadersRetriesAndErrors(t *testing.T) {
	var gets atomic.Int32
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/flaky":
			if gets.Add(1) < 3 {
				w.WriteHeader(503)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"rid": r.Header.Get("X-Request-ID"), "q": r.URL.RawQuery})
		case "/create":
			posts.Add(1)
			w.WriteHeader(503)
		case "/missing":
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":"nope"}`))
		}
	}))
	defer srv.Close()

	c, err := New(Options{Name: "users", BaseURL: srv.URL, AttemptTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ctx := httpx.WithRequestID(context.Background(), "rid-1")

	var out map[string]string
	if err := c.Get(ctx, "/flaky?x=1", &out); err != nil {
		t.Fatalf("GET with two 503s then 200: %v", err)
	}
	if out["rid"] != "rid-1" || out["q"] != "x=1" {
		t.Fatalf("got %v", out)
	}

	if err := c.Post(ctx, "/create", map[string]int{"n": 1}, nil); StatusOf(err) != 503 {
		t.Fatalf("POST 503: %v", err)
	}
	if posts.Load() != 1 {
		t.Fatalf("POST attempted %d times; non-idempotent calls must not be retried", posts.Load())
	}

	err = c.Get(ctx, "/missing", nil)
	if StatusOf(err) != 404 {
		t.Fatalf("404: %v", err)
	}
}

func TestRejectsAbsolutePaths(t *testing.T) {
	c, err := New(Options{Name: "users", BaseURL: "http://users:8080"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Get(context.Background(), "http://evil.example/x", nil); err == nil {
		t.Fatal("absolute URL must be refused (requests stay on the target service)")
	}
	if _, err := New(Options{Name: "x", BaseURL: "users:8080"}); err == nil {
		t.Fatal("relative base URL must be refused")
	}
}

// TestResponseOverTheCapReturnsErrResponseTooLarge: callers outside the kit can
// still detect a body over Options.MaxResponseBytes with errors.Is, now that the
// resilience package behind it is internal.
func TestResponseOverTheCapReturnsErrResponseTooLarge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 4096)))
	}))
	defer srv.Close()
	c, err := New(Options{Name: "big", BaseURL: srv.URL, MaxResponseBytes: 1024, MaxRetries: 0})
	if err != nil {
		t.Fatal(err)
	}
	req, err := c.NewRequest(context.Background(), http.MethodGet, "/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Send(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("read over the cap: err = %v, want ErrResponseTooLarge", err)
	}
}

// TestNegativeMaxRetriesMeansOneAttempt is the regression test for #148: a
// negative MaxRetries used to reach the retry loop as zero attempts, so a GET
// returned a nil response with a nil error. It must make exactly one attempt
// and report the failure.
func TestNegativeMaxRetriesMeansOneAttempt(t *testing.T) {
	var gets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gets.Add(1)
		if r.URL.Path == "/ok" {
			_, _ = w.Write([]byte(`{"ok":"yes"}`))
			return
		}
		w.WriteHeader(503)
	}))
	defer srv.Close()

	c, err := New(Options{Name: "no-retry", BaseURL: srv.URL, MaxRetries: -1, AttemptTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	if err := c.Get(ctx, "/down", nil); StatusOf(err) != 503 {
		t.Fatalf("GET 503 with retries off: err = %v, want StatusError 503", err)
	}
	if n := gets.Load(); n != 1 {
		t.Fatalf("GET attempted %d times, want 1 with MaxRetries < 0", n)
	}

	req, err := c.NewRequest(ctx, http.MethodHead, "/ok", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Send(req)
	if err != nil || resp == nil {
		t.Fatalf("HEAD with retries off: resp = %v, err = %v; never (nil, nil)", resp, err)
	}
	_ = resp.Body.Close()

	var out map[string]string
	if err := c.Get(ctx, "/ok", &out); err != nil || out["ok"] != "yes" {
		t.Fatalf("GET /ok with retries off: out = %v, err = %v", out, err)
	}
}
