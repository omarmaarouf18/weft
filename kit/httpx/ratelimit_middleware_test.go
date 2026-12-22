package httpx

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/ratelimit"
)

func okHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
}

func serve(h http.Handler, ip string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.RemoteAddr = ip + ":1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestRateLimitMiddleware(t *testing.T) {
	store := ratelimit.NewMemoryStore(ratelimit.MemoryStoreOptions{})
	h := RateLimit(ratelimit.NewRateLimiter(store, 1, time.Minute, "t"), nil)(okHandler())

	if rec := serve(h, "198.51.100.1"); rec.Code != http.StatusNoContent {
		t.Fatalf("first request = %d, want 204", rec.Code)
	}
	rec := serve(h, "198.51.100.1")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second request = %d, want 429", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "30" {
		t.Fatalf("Retry-After = %q, want 30", got)
	}
	var body map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil || body["code"] != ErrCodeRateLimited {
		t.Fatalf("body = %v (%v), want code %q", body, err, ErrCodeRateLimited)
	}
	// Keys are per client: another IP has its own budget.
	if rec := serve(h, "198.51.100.2"); rec.Code != http.StatusNoContent {
		t.Fatalf("other client = %d, want 204", rec.Code)
	}
}

func TestRateLimitMiddlewareKeyAndNil(t *testing.T) {
	store := ratelimit.NewMemoryStore(ratelimit.MemoryStoreOptions{})
	// An empty key exempts the request.
	exempt := RateLimit(ratelimit.NewRateLimiter(store, 0, time.Minute, "t"), func(*http.Request) string { return "" })(okHandler())
	for i := 0; i < 3; i++ {
		if rec := serve(exempt, "198.51.100.1"); rec.Code != http.StatusNoContent {
			t.Fatalf("exempt request %d = %d, want 204", i+1, rec.Code)
		}
	}
	// A nil limiter fails closed, like a limiter without a store.
	if rec := serve(RateLimit(nil, nil)(okHandler()), "198.51.100.1"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil limiter = %d, want 503", rec.Code)
	}
}

func TestRateLimitMiddlewareUnavailable(t *testing.T) {
	// A limiter without a store fails closed with 503, not 429.
	rec := serve(RateLimit(ratelimit.NewRateLimiter(nil, 100, time.Minute, "t"), nil)(okHandler()), "198.51.100.1")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("no store = %d, want 503", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "30" {
		t.Fatalf("Retry-After = %q, want 30", got)
	}
	var body SafeError
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil || body.Code != ErrCodeUnavailable || body.RequestID == "" {
		t.Fatalf("body = %+v (%v), want a safe 503 with a request id", body, err)
	}
}

func TestWriteDecision(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	cases := []struct {
		d          ratelimit.Decision
		wrote      bool
		code       int
		retryAfter string
	}{
		{ratelimit.Decision{Outcome: ratelimit.Allow}, false, http.StatusOK, ""},
		{ratelimit.Decision{Outcome: ratelimit.Limited, Wait: 1500 * time.Millisecond}, true, http.StatusTooManyRequests, "2"},
		{ratelimit.Decision{Outcome: ratelimit.Limited}, true, http.StatusTooManyRequests, "1"},
		{ratelimit.Decision{Outcome: ratelimit.Unavailable, Wait: 30 * time.Second, Err: errors.New("secret backend detail")}, true, http.StatusServiceUnavailable, "30"},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		if got := WriteDecision(rec, req, c.d); got != c.wrote {
			t.Fatalf("%v: wrote = %v, want %v", c.d.Outcome, got, c.wrote)
		}
		if rec.Code != c.code || rec.Header().Get("Retry-After") != c.retryAfter {
			t.Fatalf("%v: %d Retry-After %q, want %d %q", c.d.Outcome, rec.Code, rec.Header().Get("Retry-After"), c.code, c.retryAfter)
		}
		if strings.Contains(rec.Body.String(), "secret backend detail") {
			t.Fatalf("%v: the cause leaked to the client: %s", c.d.Outcome, rec.Body.String())
		}
	}
}
