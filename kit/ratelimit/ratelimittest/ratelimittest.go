// Package ratelimittest is the conformance suite every ratelimit.Store
// implementation must pass.
package ratelimittest

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/ratelimit"
)

// Harness is one fresh, empty store under test.
type Harness struct {
	Store ratelimit.Store
	// Advance moves the store's clock forward by d (fake clock, or a
	// server-side fast-forward). Required: windows and lockouts are timed.
	Advance func(d time.Duration)
}

// Lockout durations may be rounded by a driver; results are accepted
// within this tolerance.
const tolerance = time.Second

var (
	rate    = ratelimit.Policy{Limit: 3, Window: time.Minute, Lockout: 30 * time.Second, MaxLockout: 5 * time.Minute}
	failure = ratelimit.Policy{Limit: 4, Window: 24 * time.Hour, Lockout: 30 * time.Second, MaxLockout: 5 * time.Minute, KeepCount: true}
	perWin  = ratelimit.Policy{Limit: 3, Window: time.Minute, Lockout: 30 * time.Second, MaxLockout: 5 * time.Minute, FixedWindow: true}
	fixed   = ratelimit.Policy{Limit: 2, Window: 24 * time.Hour, Lockout: 5 * time.Minute, MaxLockout: 5 * time.Minute}
)

// Run executes the suite; newHarness is called once per subtest.
func Run(t *testing.T, newHarness func(t *testing.T) Harness) {
	t.Helper()
	ctx := context.Background()

	t.Run("allow up to the limit then lock", func(t *testing.T) {
		h := newHarness(t)
		for i := 1; i <= rate.Limit; i++ {
			if r := allow(t, h, "k", rate); r.Locked {
				t.Fatalf("event %d locked, limit is %d", i, rate.Limit)
			}
		}
		r := allow(t, h, "k", rate)
		near(t, r, true, 30*time.Second)
		r = allow(t, h, "k", rate)
		near(t, r, true, 30*time.Second) // still locked, not counted
		if d, err := h.Store.Locked(ctx, "k"); err != nil || d <= 0 {
			t.Fatalf("Locked = %v, %v", d, err)
		}
	})

	t.Run("keys are independent", func(t *testing.T) {
		h := newHarness(t)
		for i := 0; i <= rate.Limit; i++ {
			allow(t, h, "a", rate)
		}
		if r := allow(t, h, "b", rate); r.Locked {
			t.Fatal("locking a must not lock b")
		}
	})

	t.Run("budget restarts after the lockout", func(t *testing.T) {
		h := newHarness(t)
		for i := 0; i <= rate.Limit; i++ {
			allow(t, h, "k", rate)
		}
		h.Advance(31 * time.Second)
		for i := 1; i <= rate.Limit; i++ {
			if r := allow(t, h, "k", rate); r.Locked {
				t.Fatalf("event %d after the lockout was refused: the counter must restart", i)
			}
		}
	})

	t.Run("counter expires a window after the last event", func(t *testing.T) {
		h := newHarness(t)
		for i := 0; i < rate.Limit; i++ {
			allow(t, h, "k", rate)
		}
		h.Advance(rate.Window + time.Second)
		if r := allow(t, h, "k", rate); r.Locked {
			t.Fatal("a stale counter was still counted")
		}
	})

	t.Run("without FixedWindow events less than a window apart add up", func(t *testing.T) {
		h := newHarness(t)
		for i := 1; i <= rate.Limit; i++ {
			if r := record(t, h, "k", rate); r.Locked {
				t.Fatalf("event %d locked, limit is %d", i, rate.Limit)
			}
			h.Advance(40 * time.Second)
		}
		near(t, record(t, h, "k", rate), true, 30*time.Second)
	})

	t.Run("FixedWindow ends a window after the first event", func(t *testing.T) {
		h := newHarness(t)
		// One event every 25 s is below 3 per minute: it never locks.
		for i := 1; i <= 5*perWin.Limit; i++ {
			if r := allow(t, h, "steady", perWin); r.Locked {
				t.Fatalf("event %d of a steady client below the limit was locked", i)
			}
			h.Advance(25 * time.Second)
		}
	})

	t.Run("FixedWindow still locks above the limit in one window", func(t *testing.T) {
		h := newHarness(t)
		for i := 1; i <= perWin.Limit; i++ {
			if r := allow(t, h, "k", perWin); r.Locked {
				t.Fatalf("event %d locked, limit is %d", i, perWin.Limit)
			}
			h.Advance(15 * time.Second)
		}
		near(t, allow(t, h, "k", perWin), true, 30*time.Second)
		h.Advance(31 * time.Second)
		for i := 1; i <= perWin.Limit; i++ {
			if r := allow(t, h, "k", perWin); r.Locked {
				t.Fatalf("event %d after the lockout was refused: the counter must restart", i)
			}
		}
		near(t, allow(t, h, "k", perWin), true, 30*time.Second)
	})

	t.Run("escalating failures double up to the cap", func(t *testing.T) {
		h := newHarness(t)
		for i := 1; i <= failure.Limit; i++ {
			if r := record(t, h, "u", failure); r.Locked {
				t.Fatalf("failure %d locked, limit is %d", i, failure.Limit)
			}
		}
		for _, want := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute, 5 * time.Minute} {
			near(t, record(t, h, "u", failure), true, want)
		}
	})

	t.Run("fixed lockout resets the counter", func(t *testing.T) {
		h := newHarness(t)
		record(t, h, "r", fixed)
		record(t, h, "r", fixed)
		near(t, record(t, h, "r", fixed), true, 5*time.Minute)
		h.Advance(5*time.Minute + time.Second)
		if d, _ := h.Store.Locked(ctx, "r"); d != 0 {
			t.Fatalf("still locked %v after the lockout", d)
		}
		if r := record(t, h, "r", fixed); r.Locked {
			t.Fatal("the first failure after a lockout must not lock again")
		}
	})

	t.Run("reset clears counter and lockout", func(t *testing.T) {
		h := newHarness(t)
		for i := 0; i <= failure.Limit; i++ {
			record(t, h, "u", failure)
		}
		if err := h.Store.Reset(ctx, "u"); err != nil {
			t.Fatal(err)
		}
		if d, _ := h.Store.Locked(ctx, "u"); d != 0 {
			t.Fatalf("locked %v after Reset", d)
		}
		if r := record(t, h, "u", failure); r.Locked {
			t.Fatal("counter survived Reset")
		}
	})

	t.Run("parallel events never exceed the limit", func(t *testing.T) {
		h := newHarness(t)
		p := ratelimit.Policy{Limit: 10, Window: time.Minute, Lockout: time.Minute}
		var allowed atomic.Int64
		var wg sync.WaitGroup
		for i := 0; i < 50; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r, err := h.Store.Allow(ctx, "burst", p)
				if err != nil {
					t.Error(err)
					return
				}
				if !r.Locked {
					allowed.Add(1)
				}
			}()
		}
		wg.Wait()
		if n := allowed.Load(); n != int64(p.Limit) {
			t.Fatalf("%d of 50 parallel events allowed, want exactly %d", n, p.Limit)
		}
	})
}

func allow(t *testing.T, h Harness, key string, p ratelimit.Policy) ratelimit.Result {
	t.Helper()
	r, err := h.Store.Allow(context.Background(), key, p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func record(t *testing.T, h Harness, key string, p ratelimit.Policy) ratelimit.Result {
	t.Helper()
	r, err := h.Store.Record(context.Background(), key, p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func near(t *testing.T, r ratelimit.Result, locked bool, d time.Duration) {
	t.Helper()
	if r.Locked != locked {
		t.Fatalf("Locked = %v, want %v", r.Locked, locked)
	}
	if diff := r.RetryAfter - d; diff > tolerance || diff < -tolerance {
		t.Fatalf("RetryAfter = %v, want about %v", r.RetryAfter, d)
	}
}
