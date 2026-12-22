package ratelimit_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/kit/ratelimit/ratelimittest"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func memory() (*ratelimit.MemoryStore, *clock) {
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	return ratelimit.NewMemoryStore(ratelimit.MemoryStoreOptions{Now: c.Now}), c
}

func TestMemoryStoreConformance(t *testing.T) {
	ratelimittest.Run(t, func(t *testing.T) ratelimittest.Harness {
		s, c := memory()
		return ratelimittest.Harness{Store: s, Advance: c.Advance}
	})
}

// A client at 6 requests per minute never meets a limit of 300 per minute.
// Before Policy.FixedWindow it was locked at request 301, 50 minutes in.
func TestRateLimiterNeverLocksASteadyClientBelowTheLimit(t *testing.T) {
	s, c := memory()
	rl := ratelimit.NewRateLimiter(s, 300, time.Minute, "api")
	for i := 1; i <= 1000; i++ {
		if limited, ttl := rl.CheckAndRecord("ip"); limited {
			t.Fatalf("request %d limited for %v", i, ttl)
		}
		c.Advance(10 * time.Second)
	}
}

func TestRateLimiter(t *testing.T) {
	s, c := memory()
	rl := ratelimit.NewRateLimiter(s, 2, time.Minute, "api")
	for i := 0; i < 2; i++ {
		if limited, _ := rl.CheckAndRecord("ip"); limited {
			t.Fatalf("request %d limited", i+1)
		}
	}
	limited, ttl := rl.CheckAndRecord("ip")
	if !limited || ttl != 30*time.Second {
		t.Fatalf("third request = %v %v, want limited for 30s", limited, ttl)
	}
	// Another limiter on the same store does not share the budget.
	if limited, _ := ratelimit.NewRateLimiter(s, 2, time.Minute, "other").CheckAndRecord("ip"); limited {
		t.Fatal("prefixes must keep limiters apart")
	}
	c.Advance(31 * time.Second)
	if limited, _ := rl.CheckAndRecord("ip"); limited {
		t.Fatal("budget did not restart after the lockout")
	}
	if limited, _ := rl.CheckAndRecord(""); limited {
		t.Fatal("an empty key is never limited")
	}
}

func TestAuthRateLimiter(t *testing.T) {
	s, _ := memory()
	rl := ratelimit.NewAuthRateLimiter(s, "login")
	for i := 1; i <= 4; i++ {
		if d := rl.RecordFailure("u"); d != 0 {
			t.Fatalf("failure %d locked for %v", i, d)
		}
	}
	if d := rl.RecordFailure("u"); d != 30*time.Second {
		t.Fatalf("5th failure locked for %v, want 30s", d)
	}
	if locked, d := rl.IsLocked("u"); !locked || d != 30*time.Second {
		t.Fatalf("IsLocked = %v %v", locked, d)
	}
	if d := rl.RecordFailure("u"); d != time.Minute {
		t.Fatalf("6th failure locked for %v, want 1m", d)
	}
	rl.Reset("u")
	if locked, _ := rl.IsLocked("u"); locked {
		t.Fatal("still locked after Reset")
	}
}

// Without a store every limiter must deny (fail closed) and never panic.
func TestNoStoreFailsClosed(t *testing.T) {
	limited, ttl, err := ratelimit.NewRateLimiter(nil, 100, time.Minute, "x").CheckAndRecordDetailed("k")
	if !limited || ttl <= 0 || !errors.Is(err, ratelimit.ErrNoStore) {
		t.Fatalf("got %v %v %v; want denied with ErrNoStore", limited, ttl, err)
	}
	var nilRL *ratelimit.RateLimiter
	if limited, _ := nilRL.CheckAndRecord("k"); !limited {
		t.Fatal("nil limiter must deny")
	}
	a := ratelimit.NewAuthRateLimiter(nil, "x")
	if locked, _ := a.IsLocked("k"); !locked || a.RecordFailure("k") <= 0 {
		t.Fatal("auth limiter without a store must fail closed")
	}
	a.Reset("k")
	var nilAuth *ratelimit.AuthRateLimiter
	if locked, _ := nilAuth.IsLocked("k"); !locked {
		t.Fatal("nil auth limiter must deny")
	}
}

// failing is a Store whose every call errors.
type failing struct{}

func (failing) Allow(context.Context, string, ratelimit.Policy) (ratelimit.Result, error) {
	return ratelimit.Result{}, errors.New("down")
}
func (failing) Record(context.Context, string, ratelimit.Policy) (ratelimit.Result, error) {
	return ratelimit.Result{}, errors.New("down")
}
func (failing) Locked(context.Context, string) (time.Duration, error) { return 0, errors.New("down") }
func (failing) Reset(context.Context, string) error                   { return errors.New("down") }

func TestStoreErrorsFailClosed(t *testing.T) {
	if limited, _ := ratelimit.NewRateLimiter(failing{}, 100, time.Minute, "x").CheckAndRecord("k"); !limited {
		t.Fatal("store error must deny")
	}
	a := ratelimit.NewAuthRateLimiter(failing{}, "x")
	if locked, _ := a.IsLocked("k"); !locked || a.RecordFailure("k") <= 0 {
		t.Fatal("auth limiter must fail closed on store errors")
	}
}

func TestPolicyLockoutFor(t *testing.T) {
	p := ratelimit.Policy{Limit: 2, Lockout: time.Second, MaxLockout: 5 * time.Second}
	for count, want := range map[int64]time.Duration{0: 0, 2: 0, 3: time.Second, 4: 2 * time.Second, 5: 4 * time.Second, 6: 5 * time.Second, 60: 5 * time.Second} {
		if got := p.LockoutFor(count); got != want {
			t.Errorf("LockoutFor(%d) = %v, want %v", count, got, want)
		}
	}
}
