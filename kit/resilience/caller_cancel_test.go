package resilience

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// slowServer answers /slow only when the test ends and everything else at once.
func slowServer(t *testing.T) (url string, arrived chan struct{}) {
	t.Helper()
	release := make(chan struct{})
	arrived = make(chan struct{}, 64)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/slow" {
			return
		}
		arrived <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	return srv.URL, arrived
}

func get(t *testing.T, ctx context.Context, rt http.RoundTripper, url string) error {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := rt.RoundTrip(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	return err
}

func abort(t *testing.T, rt http.RoundTripper, url string, arrived chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { <-arrived; cancel() }()
	if err := get(t, ctx, rt, url+"/slow"); !errors.Is(err, context.Canceled) {
		t.Fatalf("aborted request: got %v, want context.Canceled", err)
	}
}

// Clients that hang up must not open the breaker for everyone else.
func TestCallerCancelDoesNotOpenBreaker(t *testing.T) {
	url, arrived := slowServer(t)
	rt := NewRoundTripper(http.DefaultTransport, "cancel", 2, 5*time.Second)
	for i := 0; i < 20; i++ {
		abort(t, rt, url, arrived)
	}
	if got := rt.Stats(); got.State != "closed" || got.Failures != 0 || got.Successes != 0 {
		t.Fatalf("breaker after 20 aborted requests: %+v", got)
	}
	if err := get(t, context.Background(), rt, url+"/ok"); err != nil {
		t.Fatalf("a healthy request after the aborts: %v", err)
	}
}

// An abort does not count as a success either: it must not erase the failures
// of a peer that really is failing.
func TestCallerCancelDoesNotHideAFailingPeer(t *testing.T) {
	url, arrived := slowServer(t)
	rt := NewRoundTripper(http.DefaultTransport, "mixed", 0, 5*time.Second)
	for i := 0; i < 5; i++ {
		if err := get(t, context.Background(), rt, "http://127.0.0.1:1"); err == nil {
			t.Fatal("expected a connection error")
		}
		if i < 4 {
			abort(t, rt, url, arrived)
		}
	}
	if got := rt.Stats().State; got != "open" {
		t.Fatalf("breaker = %s after 5 real failures, want open", got)
	}
}

// A peer slower than the caller's deadline is a failing peer.
func TestCallerDeadlineStillCounts(t *testing.T) {
	url, _ := slowServer(t)
	rt := NewRoundTripper(http.DefaultTransport, "deadline", 0, 5*time.Second)
	for i := 0; i < 5; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		_ = get(t, ctx, rt, url+"/slow")
		cancel()
	}
	if got := rt.Stats().State; got != "open" {
		t.Fatalf("breaker = %s after 5 timeouts, want open", got)
	}
}
