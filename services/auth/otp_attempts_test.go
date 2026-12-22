package main

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gatedKV holds every read of a one-time code until n readers have arrived
// (or a short timeout passes), so that parallel verifications are really
// in flight together when they look at the code.
type gatedKV struct {
	KV
	n       int32
	reads   atomic.Int32
	arrived chan struct{}
	once    sync.Once
}

func (g *gatedKV) Get(ctx context.Context, key string) (string, error) {
	if strings.HasPrefix(key, "auth:otp:email:") {
		if g.reads.Add(1) == g.n {
			g.once.Do(func() { close(g.arrived) })
		}
		select {
		case <-g.arrived:
		case <-time.After(500 * time.Millisecond):
		}
	}
	return g.KV.Get(ctx, key)
}

// TestParallelGuessesStayWithinTheAttemptBudget sends a burst of wrong
// codes at once. However they interleave, at most MaxAttempts of them may
// be compared with the code, and the code is spent afterwards.
func TestParallelGuessesStayWithinTheAttemptBudget(t *testing.T) {
	h := newHarness(t)
	const burst = 20
	g := &gatedKV{KV: h.a.kv, n: burst, arrived: make(chan struct{})}
	h.a.kv = g

	dest := "eve@example.com"
	h.do("POST", "/auth/otp/request", "", map[string]string{"channel": "email", "destination": dest})
	real := h.cap.code(t, dest)

	var wg sync.WaitGroup
	statuses := make(chan int, burst)
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st, _ := h.do("POST", "/auth/otp/verify", "", map[string]string{"channel": "email", "destination": dest, "code": "999999x"})
			statuses <- st
		}()
	}
	wg.Wait()
	close(statuses)
	for st := range statuses {
		if st == 200 {
			t.Fatal("a wrong code signed in")
		}
	}
	if got, budget := g.reads.Load(), int32(h.a.cfg.MaxAttempts); got > budget {
		t.Fatalf("%d parallel guesses were compared with the code, want at most %d", got, budget)
	}
	if st, _ := h.do("POST", "/auth/otp/verify", "", map[string]string{"channel": "email", "destination": dest, "code": real}); st == 200 {
		t.Fatal("the code still signed in after its attempts were spent")
	}
}

// TestNewCodeGetsAFreshAttemptBudget: spending one code's attempts does not
// eat into the next code's, and a correct code within the budget works.
func TestNewCodeGetsAFreshAttemptBudget(t *testing.T) {
	h := newHarness(t)
	dest := "frank@example.com"
	verify := func(code string) int {
		st, _ := h.do("POST", "/auth/otp/verify", "", map[string]string{"channel": "email", "destination": dest, "code": code})
		return st
	}

	h.do("POST", "/auth/otp/request", "", map[string]string{"channel": "email", "destination": dest})
	for i := 0; i < 3; i++ {
		if st := verify("999999x"); st != 401 {
			t.Fatalf("wrong code %d: %d, want 401", i, st)
		}
	}
	// A new code: the three attempts above do not count against it.
	h.cap.mu.Lock()
	delete(h.cap.codes, dest)
	h.cap.mu.Unlock()
	h.do("POST", "/auth/otp/request", "", map[string]string{"channel": "email", "destination": dest})
	real := h.cap.code(t, dest)
	if st := verify("999999x"); st != 401 {
		t.Fatalf("wrong code on the new code: %d, want 401", st)
	}
	if st := verify(real); st != 200 {
		t.Fatalf("correct new code: %d, want 200", st)
	}
}

// TestAttemptStoreDownFailsClosed: without the shared store a code is
// never compared.
func TestAttemptStoreDownFailsClosed(t *testing.T) {
	h := newHarness(t)
	dest := "grace@example.com"
	h.do("POST", "/auth/otp/request", "", map[string]string{"channel": "email", "destination": dest})
	real := h.cap.code(t, dest)
	h.a.attempts = nil
	if st, _ := h.do("POST", "/auth/otp/verify", "", map[string]string{"channel": "email", "destination": dest, "code": real}); st != 401 {
		t.Fatalf("verify with no attempt store: %d, want 401", st)
	}
}
