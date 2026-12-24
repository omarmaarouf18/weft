package ratelimit_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/ratelimit"
)

// One machine owns a whole IPv6 /64: moving to another address inside it must
// not give it a new budget, in any limiter.
func TestIPv6ClientsAreLimitedByNetwork(t *testing.T) {
	addr := func(i int) string { return fmt.Sprintf("2001:db8:1:2::%x", i+1) }
	const neighbour = "2001:db8:1:3::1"

	t.Run("RateLimiter", func(t *testing.T) {
		s, _ := memory()
		rl := ratelimit.NewRateLimiter(s, 3, time.Minute, "api")
		for i := 0; i < 3; i++ {
			if limited, _ := rl.CheckAndRecord(addr(i)); limited {
				t.Fatalf("request %d limited", i+1)
			}
		}
		if limited, _ := rl.CheckAndRecord(addr(3)); !limited {
			t.Fatal("a new address in the same /64 got a new budget")
		}
		if d := rl.Decide(addr(4) + "%eth0"); d.Outcome != ratelimit.Limited {
			t.Fatalf("Decide = %+v, want limited", d)
		}
		if limited, _ := rl.CheckAndRecord(neighbour); limited {
			t.Fatal("another /64 was limited")
		}
	})
	t.Run("AuthRateLimiter", func(t *testing.T) {
		s, _ := memory()
		rl := ratelimit.NewAuthRateLimiter(s, "login")
		for i := 0; i < 5; i++ {
			rl.RecordFailure(addr(i))
		}
		if locked, _ := rl.IsLocked(addr(9)); !locked {
			t.Fatal("a new address in the same /64 is not locked")
		}
		if locked, _ := rl.IsLocked(neighbour); locked {
			t.Fatal("another /64 is locked")
		}
		rl.Reset(addr(20))
		if locked, _ := rl.IsLocked(addr(0)); locked {
			t.Fatal("Reset must use the same key")
		}
	})
	t.Run("Lockout", func(t *testing.T) {
		s, _ := memory()
		l := ratelimit.NewLockout(s, "reviewer", perClient)
		for i := 0; i < 3; i++ {
			l.RecordFailure(addr(i))
		}
		if locked, _ := l.Locked(addr(9)); !locked {
			t.Fatal("a new address in the same /64 is not locked")
		}
	})
}

// IPv4 clients keep a budget each, however the address is written, and keys
// that are not addresses are untouched.
func TestOtherKeysAreLimitedAsTheyAre(t *testing.T) {
	s, _ := memory()
	rl := ratelimit.NewRateLimiter(s, 1, time.Minute, "api")
	for _, k := range []string{"203.0.113.7", "203.0.113.8", "sms:+201000000000", "sms:+201000000001", "user:2001:db8::1", "user:2001:db8::2"} {
		if limited, _ := rl.CheckAndRecord(k); limited {
			t.Errorf("%q shares a budget with another key", k)
		}
	}
	if limited, _ := rl.CheckAndRecord("::ffff:203.0.113.7"); !limited {
		t.Error("an IPv4-mapped address got a budget of its own")
	}
	if limited, _ := rl.CheckAndRecord("::ffff:203.0.113.9"); limited {
		t.Error("IPv4-mapped addresses must not share one budget")
	}
}
