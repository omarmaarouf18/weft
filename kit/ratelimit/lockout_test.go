package ratelimit_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/ratelimit"
)

var perClient = ratelimit.Policy{Limit: 2, Window: 24 * time.Hour, Lockout: 5 * time.Minute}

// The 3rd failure locks for the policy's lockout and the count restarts, so
// a client that waits it out gets a fresh budget instead of a longer lock.
func TestLockoutRestartsCount(t *testing.T) {
	s, c := memory()
	l := ratelimit.NewLockout(s, "reviewer", perClient)
	for round := 1; round <= 2; round++ {
		if l.RecordFailure("ip") != 0 || l.RecordFailure("ip") != 0 {
			t.Fatalf("round %d: locked before the 3rd failure", round)
		}
		if locked, _ := l.Locked("ip"); locked {
			t.Fatalf("round %d: locked under the limit", round)
		}
		if d := l.RecordFailure("ip"); d != 5*time.Minute {
			t.Fatalf("round %d: 3rd failure locked for %v, want 5m", round, d)
		}
		if locked, d := l.Locked("ip"); !locked || d != 5*time.Minute {
			t.Fatalf("round %d: Locked = %v %v, want 5m", round, locked, d)
		}
		c.Advance(5*time.Minute + time.Second)
		if locked, _ := l.Locked("ip"); locked {
			t.Fatalf("round %d: still locked after the lockout", round)
		}
	}
}

func TestLockoutReset(t *testing.T) {
	s, _ := memory()
	l := ratelimit.NewLockout(s, "reviewer", perClient)
	l.RecordFailure("ip")
	l.RecordFailure("ip")
	l.RecordFailure("ip")
	l.Reset("ip")
	if locked, _ := l.Locked("ip"); locked {
		t.Fatal("still locked after Reset")
	}
	if l.RecordFailure("ip") != 0 {
		t.Fatal("Reset did not forget the failures")
	}
}

// A global ceiling is the same limiter on one fixed key: failures of any
// client add up and, once over, every client is locked.
func TestLockoutGlobalCeiling(t *testing.T) {
	s, c := memory()
	global := ratelimit.NewLockout(s, "reviewer:global", ratelimit.Policy{Limit: 19, Window: 5 * time.Minute, Lockout: 5 * time.Minute})
	for i := 1; i <= 19; i++ {
		if d := global.RecordFailure("all"); d != 0 {
			t.Fatalf("failure %d locked the ceiling", i)
		}
	}
	if d := global.RecordFailure("all"); d != 5*time.Minute {
		t.Fatalf("20th failure locked for %v, want 5m", d)
	}
	// The window ends 5 min after the last failure: older failures expire.
	global.Reset("all")
	for i := 0; i < 19; i++ {
		global.RecordFailure("all")
	}
	c.Advance(5*time.Minute + time.Second)
	if d := global.RecordFailure("all"); d != 0 {
		t.Fatalf("failures outside the window counted: locked for %v", d)
	}
}

func TestLockoutPrefixesAndEmptyKey(t *testing.T) {
	s, _ := memory()
	a := ratelimit.NewLockout(s, "a", perClient)
	b := ratelimit.NewLockout(s, "b", perClient)
	for i := 0; i < 3; i++ {
		a.RecordFailure("k")
	}
	if locked, _ := b.Locked("k"); locked {
		t.Fatal("prefixes must keep lockouts apart")
	}
	if locked, _ := a.Locked(""); locked || a.RecordFailure("") != 0 {
		t.Fatal("an empty key is never limited")
	}
}

func TestLockoutFailsClosed(t *testing.T) {
	long := ratelimit.Policy{Limit: 2, Window: time.Hour, Lockout: time.Minute, MaxLockout: 10 * time.Minute}
	var nilLockout *ratelimit.Lockout
	cases := map[string]struct {
		l    *ratelimit.Lockout
		want time.Duration
	}{
		"no store":           {ratelimit.NewLockout(nil, "x", perClient), 5 * time.Minute},
		"store errors":       {ratelimit.NewLockout(failing{}, "x", perClient), 5 * time.Minute},
		"uses MaxLockout":    {ratelimit.NewLockout(failing{}, "x", long), 10 * time.Minute},
		"nil lockout":        {nilLockout, 5 * time.Minute},
		"zero policy":        {ratelimit.NewLockout(memoryStore(), "x", ratelimit.Policy{}), 5 * time.Minute},
		"negative limit":     {ratelimit.NewLockout(memoryStore(), "x", ratelimit.Policy{Limit: -1, Window: time.Minute, Lockout: time.Minute}), 5 * time.Minute},
		"zero lockout dur":   {ratelimit.NewLockout(memoryStore(), "x", ratelimit.Policy{Limit: 1, Window: time.Minute}), 5 * time.Minute},
		"zero window length": {ratelimit.NewLockout(memoryStore(), "x", ratelimit.Policy{Limit: 1, Lockout: time.Minute}), 5 * time.Minute},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if locked, d := tc.l.Locked("k"); !locked || d != tc.want {
				t.Fatalf("Locked = %v %v, want locked for %v", locked, d, tc.want)
			}
			if d := tc.l.RecordFailure("k"); d != tc.want {
				t.Fatalf("RecordFailure = %v, want %v", d, tc.want)
			}
			tc.l.Reset("k") // must not panic
		})
	}
}

func memoryStore() ratelimit.Store {
	s, _ := memory()
	return s
}

func ExampleNewLockout() {
	store := ratelimit.NewMemoryStore(ratelimit.MemoryStoreOptions{})
	// Each client: 5 min on the 3rd failure, then a fresh count.
	perClient := ratelimit.NewLockout(store, "signin", ratelimit.Policy{Limit: 2, Window: 24 * time.Hour, Lockout: 5 * time.Minute})
	// Every client: 5 min on the 20th failure, counted until 5 min pass without one.
	ceiling := ratelimit.NewLockout(store, "signin:global", ratelimit.Policy{Limit: 19, Window: 5 * time.Minute, Lockout: 5 * time.Minute})

	signIn := func(ip string, ok bool) string {
		if locked, d := ceiling.Locked("all"); locked {
			return fmt.Sprintf("everyone locked for %v", d.Round(time.Minute))
		}
		if locked, d := perClient.Locked(ip); locked {
			return fmt.Sprintf("locked for %v", d.Round(time.Minute))
		}
		if ok {
			perClient.Reset(ip)
			return "signed in"
		}
		perClient.RecordFailure(ip)
		ceiling.RecordFailure("all")
		return "wrong password"
	}

	for i := 0; i < 4; i++ {
		fmt.Println(signIn("203.0.113.7", false))
	}
	fmt.Println(signIn("198.51.100.2", true))
	// Output:
	// wrong password
	// wrong password
	// wrong password
	// locked for 5m0s
	// signed in
}

// Window restarts on every failure: spaced failures that never pause for a
// whole Window keep counting, so the ceiling locks on the 20th failure even
// though no 5-minute period held 20 of them (the documented behaviour).
func TestLockoutWindowRestartsOnEachFailure(t *testing.T) {
	s, c := memory()
	global := ratelimit.NewLockout(s, "g", ratelimit.Policy{Limit: 19, Window: 5 * time.Minute, Lockout: 5 * time.Minute})
	for i := 1; i <= 19; i++ {
		if d := global.RecordFailure("all"); d != 0 {
			t.Fatalf("failure %d locked", i)
		}
		c.Advance(4 * time.Minute)
	}
	if d := global.RecordFailure("all"); d != 5*time.Minute {
		t.Fatalf("20th failure, 76 min after the first, locked for %v; want 5m", d)
	}
}
