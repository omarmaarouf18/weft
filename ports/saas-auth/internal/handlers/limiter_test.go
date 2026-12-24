package handlers

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/ratelimit"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// brokenStore fails every call.
type brokenStore struct{ ratelimit.Store }

var errStore = errors.New("store down")

func (brokenStore) Allow(context.Context, string, ratelimit.Policy) (ratelimit.Result, error) {
	return ratelimit.Result{}, errStore
}
func (brokenStore) Record(context.Context, string, ratelimit.Policy) (ratelimit.Result, error) {
	return ratelimit.Result{}, errStore
}
func (brokenStore) Locked(context.Context, string) (time.Duration, error) { return 0, errStore }
func (brokenStore) Reset(context.Context, string) error                   { return errStore }

func TestReviewerLimiterThirdFailureLocksFiveMinutesAndRestarts(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	rl := NewRateLimiter(ratelimit.NewMemoryStore(ratelimit.MemoryStoreOptions{Now: func() time.Time { return now }}), quiet)

	for i := 1; i <= 2; i++ {
		if d := rl.RecordReviewerFailure("c1"); !d.Allowed() {
			t.Fatalf("failure %d = %+v", i, d)
		}
	}
	if d := rl.RecordReviewerFailure("c1"); d.Outcome != ratelimit.Limited || d.Wait != 5*time.Minute {
		t.Fatalf("third failure = %+v, want locked for 5m", d)
	}
	if rl.CheckReviewer("c1").Allowed() {
		t.Fatal("client is not locked after the lockout")
	}
	if !rl.CheckReviewer("c2").Allowed() {
		t.Fatal("another client is locked")
	}
	now = now.Add(5*time.Minute + time.Second)
	if !rl.CheckReviewer("c1").Allowed() {
		t.Fatal("still locked after the lockout")
	}
	// The counter starts again: two more failures do not lock.
	for i := 1; i <= 2; i++ {
		if d := rl.RecordReviewerFailure("c1"); !d.Allowed() {
			t.Fatalf("failure %d after the lockout = %+v", i, d)
		}
	}
}

func TestReviewerGlobalCeilingLocksEverySignIn(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	rl := NewRateLimiter(ratelimit.NewMemoryStore(ratelimit.MemoryStoreOptions{Now: func() time.Time { return now }}), quiet)
	for i := 1; i <= 19; i++ {
		if d := rl.RecordReviewerGlobalFailure(); !d.Allowed() {
			t.Fatalf("failure %d engaged the ceiling", i)
		}
	}
	if d := rl.RecordReviewerGlobalFailure(); d.Outcome != ratelimit.Limited || d.Wait != 5*time.Minute {
		t.Fatalf("the 20th failure = %+v, want locked for 5m", d)
	}
	if rl.CheckReviewerGlobal().Allowed() {
		t.Fatal("the ceiling is not engaged")
	}
	rl.ResetReviewerGlobal()
	if !rl.CheckReviewerGlobal().Allowed() {
		t.Fatal("the ceiling survives a reset")
	}
}

func TestLimiterFailsClosed(t *testing.T) {
	calls := map[string]func(*RateLimiter) ratelimit.Decision{
		"Count":                       func(rl *RateLimiter) ratelimit.Decision { return rl.Count("c") },
		"Check":                       func(rl *RateLimiter) ratelimit.Decision { return rl.Check("c") },
		"Check email":                 func(rl *RateLimiter) ratelimit.Decision { return rl.Check("c@example.com") },
		"CheckReviewer":               func(rl *RateLimiter) ratelimit.Decision { return rl.CheckReviewer("c") },
		"RecordReviewerFailure":       func(rl *RateLimiter) ratelimit.Decision { return rl.RecordReviewerFailure("c") },
		"CheckReviewerGlobal":         (*RateLimiter).CheckReviewerGlobal,
		"RecordReviewerGlobalFailure": (*RateLimiter).RecordReviewerGlobalFailure,
	}
	for name, rl := range map[string]*RateLimiter{
		"no store": NewRateLimiter(nil, quiet), "failing store": NewRateLimiter(brokenStore{}, quiet), "nil limiter": nil,
	} {
		for call, f := range calls {
			if d := f(rl); d.Outcome != ratelimit.Unavailable || d.Err == nil || d.Wait != unavailableWait {
				t.Errorf("%s: %s = %+v, want unavailable for %v", name, call, d, unavailableWait)
			}
		}
	}
}

// The tests of the original service ask the limiter these questions.
func (rl *RateLimiter) IsLocked(key string) (bool, time.Duration) {
	d := rl.Check(key)
	return !d.Allowed(), d.Wait
}

func TestReviewerDenial(t *testing.T) {
	down := unavailable(errStore)
	limited := func(d time.Duration) ratelimit.Decision {
		return ratelimit.Decision{Outcome: ratelimit.Limited, Wait: d}
	}
	if err := reviewerDenial(ratelimit.Decision{}, ratelimit.Decision{}); err != nil {
		t.Fatalf("allowed = %v", err)
	}
	var rle *ReviewerRateLimitError
	if err := reviewerDenial(limited(time.Minute), down, limited(5*time.Minute), limited(time.Second)); !errors.As(err, &rle) || rle.Remaining != 5*time.Minute {
		t.Fatalf("a known lockout = %v, want the longest one", err)
	}
	if err := reviewerDenial(ratelimit.Decision{}, down); errors.As(err, &rle) || !errors.Is(err, errStore) {
		t.Fatalf("an outage = %v, want the store's error and no lockout", err)
	}
}

func TestClientIPIsBelievedOnlyFromTheGateway(t *testing.T) {
	a := &Auth{gatewayIdentity: "api-gateway", log: quiet}
	for _, tt := range []struct {
		name, peer, want string
	}{
		{"gateway", "api-gateway", "203.0.113.9"},
		{"another service", "chat-service", "10.0.0.5"},
		{"no certificate", "", "10.0.0.5"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/auth/login", nil)
			r.RemoteAddr = "10.0.0.5:4444"
			r.Header.Set("X-Forwarded-For", "203.0.113.9, 10.1.1.1")
			if tt.peer != "" {
				setPeer(r, tt.peer)
			}
			if got := a.getClientIP(r); got != tt.want {
				t.Fatalf("client IP = %q, want %q", got, tt.want)
			}
		})
	}
	// Without a configured gateway identity nobody is believed.
	b := &Auth{log: quiet}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.0.0.5:4444"
	r.Header.Set("X-Forwarded-For", "203.0.113.9")
	setPeer(r, "api-gateway")
	if got := b.getClientIP(r); got != "10.0.0.5" {
		t.Fatalf("client IP = %q without a gateway identity, want 10.0.0.5", got)
	}
}
