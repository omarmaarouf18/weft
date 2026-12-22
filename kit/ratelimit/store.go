package ratelimit

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Policy describes one counter with a lockout. Every limiter in this
// package is a Policy; a Store only needs to apply it atomically.
//
// A key's counter grows by one per event and disappears Window after the
// last event, or after the first one with FixedWindow. When it exceeds Limit the key is locked out for
// Lockout·2^(count−Limit−1), at most MaxLockout. Unless KeepCount is set the
// counter then restarts, so a client that waits out the lockout gets a fresh
// budget; with KeepCount every further event while over the limit locks for
// longer (brute-force protection).
type Policy struct {
	Limit      int           // events allowed before a lockout (>= 0)
	Window     time.Duration // counter lifetime after the last (FixedWindow: first) event (> 0)
	Lockout    time.Duration // first lockout (> 0)
	MaxLockout time.Duration // cap for the doubling; <= Lockout means fixed
	KeepCount  bool          // keep counting after a lockout (escalate)

	// FixedWindow ends the count Window after its first event instead of
	// after its last one, which makes the Policy "Limit events per Window".
	// Without it a steady client below that rate still locks in the end,
	// because every event keeps the count alive: right for failures, wrong
	// for ordinary requests. NewRateLimiter sets it.
	FixedWindow bool
}

// LockoutFor is the lockout that count events produce under p, or 0 when
// count is within the limit. Drivers that cannot run the formula natively
// may precompute it.
func (p Policy) LockoutFor(count int64) time.Duration {
	if count <= int64(p.Limit) {
		return 0
	}
	d := p.Lockout
	max := p.MaxLockout
	if max < d {
		max = d
	}
	for i := int64(0); i < count-int64(p.Limit)-1 && d < max; i++ {
		d *= 2
	}
	if d > max {
		d = max
	}
	return d
}

// Result is the outcome of one event.
type Result struct {
	Locked     bool          // the key is locked out (before or because of this event)
	RetryAfter time.Duration // remaining lockout when Locked
}

// Store applies Policies. Implementations must make Allow and Record
// atomic per key across every instance sharing the store, or a burst of
// parallel requests can exceed the limit. Every implementation passes
// ratelimittest.Run.
type Store interface {
	// Allow is the rate-limit check: when key is locked it reports the
	// remaining lockout without counting; otherwise it counts the event
	// and locks the key if the count now exceeds the limit.
	Allow(ctx context.Context, key string, p Policy) (Result, error)
	// Record counts a failure even while key is locked (login and OTP
	// attempts), and locks it if the count exceeds the limit.
	Record(ctx context.Context, key string, p Policy) (Result, error)
	// Locked returns the remaining lockout of key, or 0.
	Locked(ctx context.Context, key string) (time.Duration, error)
	// Reset forgets key's counter and lockout.
	Reset(ctx context.Context, key string) error
}

// ErrNoStore marks a limiter built without a Store. It cannot evaluate a
// request, so it fails closed: the request is denied and the caller can
// tell why.
var ErrNoStore = errors.New("ratelimit: no store configured")

// MemoryStore is a Store for one process (dev, tests, single instance).
type MemoryStore struct {
	mu   sync.Mutex
	now  func() time.Time
	keys map[string]*memKey
	ops  int
}

type memKey struct {
	count       int64
	countUntil  time.Time
	lockedUntil time.Time
}

// MemoryStoreOptions configures NewMemoryStore.
type MemoryStoreOptions struct {
	Now func() time.Time // clock (tests); default time.Now
}

// NewMemoryStore returns an empty in-memory Store.
func NewMemoryStore(o MemoryStoreOptions) *MemoryStore {
	if o.Now == nil {
		o.Now = time.Now
	}
	return &MemoryStore{now: o.Now, keys: map[string]*memKey{}}
}

// Allow implements Store.
func (m *MemoryStore) Allow(_ context.Context, key string, p Policy) (Result, error) {
	return m.event(key, p, true), nil
}

// Record implements Store.
func (m *MemoryStore) Record(_ context.Context, key string, p Policy) (Result, error) {
	return m.event(key, p, false), nil
}

func (m *MemoryStore) event(key string, p Policy, gate bool) Result {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.sweep(now)
	k := m.keys[key]
	if k == nil {
		k = &memKey{}
		m.keys[key] = k
	}
	if gate && now.Before(k.lockedUntil) {
		return Result{Locked: true, RetryAfter: k.lockedUntil.Sub(now)}
	}
	if !now.Before(k.countUntil) {
		k.count = 0
	}
	k.count++
	if k.count == 1 || !p.FixedWindow {
		k.countUntil = now.Add(p.Window)
	}
	if d := p.LockoutFor(k.count); d > 0 {
		if !p.KeepCount {
			k.count, k.countUntil = 0, time.Time{}
		}
		k.lockedUntil = now.Add(d)
		return Result{Locked: true, RetryAfter: d}
	}
	return Result{}
}

// Locked implements Store.
func (m *MemoryStore) Locked(_ context.Context, key string) (time.Duration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if k := m.keys[key]; k != nil {
		if d := k.lockedUntil.Sub(m.now()); d > 0 {
			return d, nil
		}
	}
	return 0, nil
}

// Reset implements Store.
func (m *MemoryStore) Reset(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.keys, key)
	return nil
}

// sweep drops idle keys every 1024 operations so memory stays bounded.
func (m *MemoryStore) sweep(now time.Time) {
	m.ops++
	if m.ops%1024 != 0 {
		return
	}
	for key, k := range m.keys {
		if !now.Before(k.countUntil) && !now.Before(k.lockedUntil) {
			delete(m.keys, key)
		}
	}
}
