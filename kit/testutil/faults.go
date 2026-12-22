package testutil

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/omarmaarouf18/weft/kit/kv"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
)

// Operations of a kv.Store, as FaultKV passes them to its fault function.
const (
	OpGet     = "get"
	OpSet     = "set"
	OpDelete  = "delete"
	OpTake    = "take"
	OpReplace = "replace"
)

// FaultKV is an in-memory kv.Store for tests that can be made to fail per
// operation and per key, emptied between sub-tests, and asked which
// lifetime a key was last stored with. It stands in for the miniredis
// instance tests of Redis-backed code used to start.
type FaultKV struct {
	mu    sync.Mutex
	now   func() time.Time
	store *kv.Memory
	fail  func(op, key string) error
	ttls  map[string]time.Duration
}

var _ kv.Store = (*FaultKV)(nil)

// NewFaultKV returns an empty FaultKV. now replaces the clock of the
// underlying kv.Memory; nil means time.Now.
func NewFaultKV(now func() time.Time) *FaultKV {
	f := &FaultKV{now: now}
	f.reset()
	return f
}

func (f *FaultKV) reset() {
	f.store = kv.NewMemory(kv.MemoryOptions{Now: f.now})
	f.ttls = map[string]time.Duration{}
}

// FailWhen makes every later operation for which fn returns an error fail
// with that error, before it reaches the store. op is one of the Op
// constants. A nil fn stops the faults.
func (f *FaultKV) FailWhen(fn func(op, key string) error) {
	f.mu.Lock()
	f.fail = fn
	f.mu.Unlock()
}

// FailOn makes op fail with err for every key that starts with keyPrefix
// (an empty keyPrefix matches every key). It replaces any earlier fault.
func (f *FaultKV) FailOn(op, keyPrefix string, err error) {
	f.FailWhen(func(o, k string) error {
		if o == op && strings.HasPrefix(k, keyPrefix) {
			return err
		}
		return nil
	})
}

// Flush forgets every key and recorded lifetime (miniredis FlushAll). The
// fault function stays.
func (f *FaultKV) Flush() {
	f.mu.Lock()
	f.reset()
	f.mu.Unlock()
}

// Has reports whether key holds a live value, ignoring faults.
func (f *FaultKV) Has(key string) bool {
	_, ok, _ := f.cur().Get(context.Background(), key)
	return ok
}

// TTL is the lifetime key was last Set with, and whether key holds a live
// value. It ignores faults.
func (f *FaultKV) TTL(key string) (time.Duration, bool) {
	if !f.Has(key) {
		return 0, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ttls[key], true
}

func (f *FaultKV) cur() *kv.Memory {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.store
}

func (f *FaultKV) check(op, key string) error {
	f.mu.Lock()
	fn := f.fail
	f.mu.Unlock()
	if fn == nil {
		return nil
	}
	return fn(op, key)
}

// Get implements kv.Store.
func (f *FaultKV) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if err := f.check(OpGet, key); err != nil {
		return nil, false, err
	}
	return f.cur().Get(ctx, key)
}

// Set implements kv.Store.
func (f *FaultKV) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if err := f.check(OpSet, key); err != nil {
		return err
	}
	f.mu.Lock()
	s := f.store
	err := s.Set(ctx, key, value, ttl)
	if err == nil {
		f.ttls[key] = ttl
	}
	f.mu.Unlock()
	return err
}

// Delete implements kv.Store.
func (f *FaultKV) Delete(ctx context.Context, key string) error {
	if err := f.check(OpDelete, key); err != nil {
		return err
	}
	return f.cur().Delete(ctx, key)
}

// Take implements kv.Store.
func (f *FaultKV) Take(ctx context.Context, key string) ([]byte, bool, error) {
	if err := f.check(OpTake, key); err != nil {
		return nil, false, err
	}
	return f.cur().Take(ctx, key)
}

// Replace implements kv.Store.
func (f *FaultKV) Replace(ctx context.Context, key string, value []byte) (bool, error) {
	if err := f.check(OpReplace, key); err != nil {
		return false, err
	}
	return f.cur().Replace(ctx, key, value)
}

// Limits is an in-memory ratelimit.Store for tests that can be emptied
// between sub-tests and counts how often each key was checked or recorded.
type Limits struct {
	mu    sync.Mutex
	now   func() time.Time
	store *ratelimit.MemoryStore
	calls map[string]int
}

var _ ratelimit.Store = (*Limits)(nil)

// NewLimits returns an empty Limits. now replaces the clock of the
// underlying ratelimit.MemoryStore; nil means time.Now.
func NewLimits(now func() time.Time) *Limits {
	l := &Limits{now: now}
	l.reset()
	return l
}

func (l *Limits) reset() {
	l.store = ratelimit.NewMemoryStore(ratelimit.MemoryStoreOptions{Now: l.now})
	l.calls = map[string]int{}
}

// Flush forgets every counter, lockout and call count.
func (l *Limits) Flush() {
	l.mu.Lock()
	l.reset()
	l.mu.Unlock()
}

// Calls is how many times Allow or Record ran for keys that start with
// prefix since the last Flush.
func (l *Limits) Calls(prefix string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for k, c := range l.calls {
		if strings.HasPrefix(k, prefix) {
			n += c
		}
	}
	return n
}

// note counts a call for key and returns the current store.
func (l *Limits) note(key string) *ratelimit.MemoryStore {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls[key]++
	return l.store
}

func (l *Limits) cur() *ratelimit.MemoryStore {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.store
}

// Allow implements ratelimit.Store.
func (l *Limits) Allow(ctx context.Context, key string, p ratelimit.Policy) (ratelimit.Result, error) {
	return l.note(key).Allow(ctx, key, p)
}

// Record implements ratelimit.Store.
func (l *Limits) Record(ctx context.Context, key string, p ratelimit.Policy) (ratelimit.Result, error) {
	return l.note(key).Record(ctx, key, p)
}

// Locked implements ratelimit.Store.
func (l *Limits) Locked(ctx context.Context, key string) (time.Duration, error) {
	return l.cur().Locked(ctx, key)
}

// Reset implements ratelimit.Store.
func (l *Limits) Reset(ctx context.Context, key string) error {
	return l.cur().Reset(ctx, key)
}
