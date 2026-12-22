package ratelimit_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/ratelimit"
)

// failingStore errors on every call.
type failingStore struct{ err error }

func (f failingStore) Allow(context.Context, string, ratelimit.Policy) (ratelimit.Result, error) {
	return ratelimit.Result{}, f.err
}
func (f failingStore) Record(context.Context, string, ratelimit.Policy) (ratelimit.Result, error) {
	return ratelimit.Result{}, f.err
}
func (f failingStore) Locked(context.Context, string) (time.Duration, error) { return 0, f.err }
func (f failingStore) Reset(context.Context, string) error                   { return f.err }

func TestDecide(t *testing.T) {
	s, c := memory()
	rl := ratelimit.NewRateLimiter(s, 2, time.Minute, "api")
	for i := 0; i < 2; i++ {
		if d := rl.Decide("ip"); d != (ratelimit.Decision{Outcome: ratelimit.Allow}) || !d.Allowed() {
			t.Fatalf("request %d = %+v, want allow", i+1, d)
		}
	}
	d := rl.Decide("ip")
	if d.Outcome != ratelimit.Limited || d.Wait != 30*time.Second || d.Err != nil || d.Allowed() {
		t.Fatalf("third request = %+v, want limited for 30s", d)
	}
	c.Advance(10 * time.Second)
	if d := rl.Decide("ip"); d.Outcome != ratelimit.Limited || d.Wait != 20*time.Second {
		t.Fatalf("during lockout = %+v, want limited for the remaining 20s", d)
	}
	c.Advance(21 * time.Second)
	if d := rl.Decide("ip"); !d.Allowed() {
		t.Fatalf("after lockout = %+v, want allow", d)
	}
	if d := rl.Decide(""); !d.Allowed() {
		t.Fatalf("empty key = %+v, want allow", d)
	}
}

func TestDecideUnavailable(t *testing.T) {
	boom := errors.New("store down")
	for name, rl := range map[string]*ratelimit.RateLimiter{
		"nil limiter":   nil,
		"no store":      ratelimit.NewRateLimiter(nil, 100, time.Minute, "x"),
		"failing store": ratelimit.NewRateLimiter(failingStore{boom}, 100, time.Minute, "x"),
	} {
		t.Run(name, func(t *testing.T) {
			d := rl.Decide("k")
			if d.Outcome != ratelimit.Unavailable || d.Allowed() || d.Wait != 30*time.Second || d.Err == nil {
				t.Fatalf("got %+v, want unavailable (denied) with an error and 30s", d)
			}
			if name != "failing store" && !errors.Is(d.Err, ratelimit.ErrNoStore) {
				t.Fatalf("err = %v, want ErrNoStore", d.Err)
			}
			if name == "failing store" && !errors.Is(d.Err, boom) {
				t.Fatalf("err = %v, want the store's error", d.Err)
			}
		})
	}
}

func TestOutcomeString(t *testing.T) {
	for o, want := range map[ratelimit.Outcome]string{
		ratelimit.Allow: "allow", ratelimit.Limited: "limited", ratelimit.Unavailable: "unavailable", 99: "unknown",
	} {
		if got := o.String(); got != want {
			t.Errorf("%d.String() = %q, want %q", o, got, want)
		}
	}
}
