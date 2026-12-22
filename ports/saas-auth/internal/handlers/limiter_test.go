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
		if d := rl.RecordReviewerFailure("c1"); d != 0 {
			t.Fatalf("failure %d locked for %v", i, d)
		}
	}
	if d := rl.RecordReviewerFailure("c1"); d != 5*time.Minute {
		t.Fatalf("third failure locked for %v, want 5m", d)
	}
	if locked, _ := rl.IsReviewerLocked("c1"); !locked {
		t.Fatal("client is not locked after the lockout")
	}
	if locked, _ := rl.IsReviewerLocked("c2"); locked {
		t.Fatal("another client is locked")
	}
	now = now.Add(5*time.Minute + time.Second)
	if locked, _ := rl.IsReviewerLocked("c1"); locked {
		t.Fatal("still locked after the lockout")
	}
	// The counter starts again: two more failures do not lock.
	for i := 1; i <= 2; i++ {
		if d := rl.RecordReviewerFailure("c1"); d != 0 {
			t.Fatalf("failure %d after the lockout locked for %v", i, d)
		}
	}
}

func TestReviewerGlobalCeilingLocksEverySignIn(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	rl := NewRateLimiter(ratelimit.NewMemoryStore(ratelimit.MemoryStoreOptions{Now: func() time.Time { return now }}), quiet)
	for i := 1; i <= 19; i++ {
		if d := rl.RecordReviewerGlobalFailure(); d != 0 {
			t.Fatalf("failure %d engaged the ceiling", i)
		}
	}
	if d := rl.RecordReviewerGlobalFailure(); d != 5*time.Minute {
		t.Fatalf("the 20th failure locked for %v, want 5m", d)
	}
	if locked, _ := rl.IsReviewerGlobalLocked(); !locked {
		t.Fatal("the ceiling is not engaged")
	}
	rl.ResetReviewerGlobal()
	if locked, _ := rl.IsReviewerGlobalLocked(); locked {
		t.Fatal("the ceiling survives a reset")
	}
}

func TestLimiterFailsClosed(t *testing.T) {
	for name, store := range map[string]ratelimit.Store{"no store": nil, "failing store": brokenStore{}} {
		t.Run(name, func(t *testing.T) {
			rl := NewRateLimiter(store, quiet)
			if locked, d := rl.IsReviewerLocked("c"); !locked || d != limiterFailClose {
				t.Fatalf("IsReviewerLocked = %v, %v; want locked for %v", locked, d, limiterFailClose)
			}
			if d := rl.RecordReviewerFailure("c"); d != limiterFailClose {
				t.Fatalf("RecordReviewerFailure = %v, want %v", d, limiterFailClose)
			}
			if locked, _ := rl.IsReviewerGlobalLocked(); !locked {
				t.Fatal("the global ceiling does not deny")
			}
			if d := rl.RecordReviewerGlobalFailure(); d != limiterFailClose {
				t.Fatalf("RecordReviewerGlobalFailure = %v, want %v", d, limiterFailClose)
			}
		})
	}
	var nilLimiter *RateLimiter
	if locked, _ := nilLimiter.IsReviewerLocked("c"); !locked {
		t.Fatal("a nil limiter allows")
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
