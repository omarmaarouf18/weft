package svcclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
