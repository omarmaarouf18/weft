// Package kv is a key-value store whose entries can expire: token
// denylists, idempotency keys, short-lived caches.
//
// The core ships an in-memory Store (one process). Drivers provide shared
// ones (drivers/redis). Every implementation passes kvtest.Run.
package kv

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Store keeps byte values under string keys.
//
// Implementations are safe for concurrent use. A ttl of zero or less means
// the entry does not expire. Errors are infrastructure failures only: a
// missing key is (nil, false, nil), never an error, so callers that must
// fail closed can tell "absent" from "unknown".
type Store interface {
	// Get returns the value of key and whether it exists.
	Get(ctx context.Context, key string) (value []byte, found bool, err error)
	// Set stores value under key, replacing any previous value and lifetime.
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
	// Delete removes key. Deleting a missing key is not an error.
	Delete(ctx context.Context, key string) error
	// Take returns the value of key and deletes it, atomically: when several
	// callers take the same key at once, exactly one gets found == true
	// (one-time codes, refresh-token rotation).
	Take(ctx context.Context, key string) (value []byte, found bool, err error)
	// Replace overwrites the value of an existing key and keeps its
	// remaining lifetime (an attempt counter stored with a code). It reports
	// false, and stores nothing, when key does not exist.
	Replace(ctx context.Context, key string, value []byte) (bool, error)
}

// Value is one result of GetMany: the value of a key and whether it exists.
type Value struct {
	Data  []byte
	Found bool
}

// BatchGetter is an optional interface of a Store (ADR 0009): it reads
// several keys in one request. Redis answers it with one MGET, so a caller
// that needs several markers per operation (token revocation checks four)
// makes one round trip instead of one per marker. Use GetMany, which falls
// back to one Get per key for a store without it.
//
// GetMany returns one Value per key, in order, and fails as a whole: a
// failure is an infrastructure error, never a missing key. It is not
// atomic across keys. On a sharded store all keys must live on one shard.
type BatchGetter interface {
	GetMany(ctx context.Context, keys []string) ([]Value, error)
}

// GetMany reads keys from s, in one request when s implements BatchGetter
// and with one Get per key otherwise. An empty key is ErrEmptyKey.
func GetMany(ctx context.Context, s Store, keys ...string) ([]Value, error) {
	if b, ok := s.(BatchGetter); ok {
		return b.GetMany(ctx, keys)
	}
	out := make([]Value, len(keys))
	for i, k := range keys {
		v, found, err := s.Get(ctx, k)
		if err != nil {
			return nil, err
		}
		out[i] = Value{Data: v, Found: found}
	}
	return out, nil
}

// SetNXer is an optional interface of a Store (ADR 0009): it claims a key
// atomically. Memory and the Redis driver's KV (SET NX PX) implement it.
// Use SetNX, which reports ErrNoSetNX for a store without it.
type SetNXer interface {
	// SetNX stores value under key with ttl only if key is absent (a missing
	// or expired entry counts as absent), and reports whether it did. When
	// several callers claim the same key at once, exactly one gets true
	// (idempotency keys, in-flight locks). An existing entry is left as it
	// is, value and lifetime.
	SetNX(ctx context.Context, key string, value []byte, ttl time.Duration) (stored bool, err error)
}

// ErrNoSetNX is returned by SetNX for a store that does not implement
// SetNXer. It wraps errors.ErrUnsupported.
var ErrNoSetNX = fmt.Errorf("kv: store cannot set if absent: %w", errors.ErrUnsupported)

// SetNX claims key on s: it stores value with ttl only if key is absent and
// reports whether it did (see SetNXer). It fails with ErrNoSetNX when s does
// not implement SetNXer, rather than falling back to a Get then Set that two
// callers could both win.
func SetNX(ctx context.Context, s Store, key string, value []byte, ttl time.Duration) (bool, error) {
	n, ok := s.(SetNXer)
	if !ok {
		return false, ErrNoSetNX
	}
	return n.SetNX(ctx, key, value, ttl)
}

// ErrEmptyKey is returned for an empty key by every implementation.
var ErrEmptyKey = errors.New("kv: empty key")

// Memory is a Store held in this process: for dev, tests and single-instance
// services. Expired entries are dropped when read and swept periodically on
// writes, so memory stays bounded by the live entries.
type Memory struct {
	mu     sync.Mutex
	now    func() time.Time
	items  map[string]entry
	writes int
}

type entry struct {
	value   []byte
	expires time.Time // zero: never
}

// MemoryOptions configures NewMemory.
type MemoryOptions struct {
	// Now replaces the clock (tests). Default time.Now.
	Now func() time.Time
}

// NewMemory returns an empty in-memory Store.
func NewMemory(o MemoryOptions) *Memory {
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Memory{now: o.Now, items: map[string]entry{}}
}

// Get implements Store.
func (m *Memory) Get(_ context.Context, key string) ([]byte, bool, error) {
	if key == "" {
		return nil, false, ErrEmptyKey
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.items[key]
	if !ok {
		return nil, false, nil
	}
	if e.expired(m.now()) {
		delete(m.items, key)
		return nil, false, nil
	}
	return append([]byte(nil), e.value...), true, nil
}

// GetMany implements BatchGetter.
func (m *Memory) GetMany(_ context.Context, keys []string) ([]Value, error) {
	for _, k := range keys {
		if k == "" {
			return nil, ErrEmptyKey
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	out := make([]Value, len(keys))
	for i, k := range keys {
		e, ok := m.items[k]
		if !ok {
			continue
		}
		if e.expired(now) {
			delete(m.items, k)
			continue
		}
		out[i] = Value{Data: append([]byte(nil), e.value...), Found: true}
	}
	return out, nil
}

// Set implements Store.
func (m *Memory) Set(_ context.Context, key string, value []byte, ttl time.Duration) error {
	if key == "" {
		return ErrEmptyKey
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	e := entry{value: append([]byte(nil), value...)}
	if ttl > 0 {
		e.expires = now.Add(ttl)
	}
	m.store(now, key, e)
	return nil
}

// store writes e under key and sweeps expired entries every 1024 writes.
// m.mu must be held.
func (m *Memory) store(now time.Time, key string, e entry) {
	m.items[key] = e
	m.writes++
	if m.writes%1024 == 0 {
		for k, v := range m.items {
			if v.expired(now) {
				delete(m.items, k)
			}
		}
	}
}

var _ SetNXer = (*Memory)(nil)

// SetNX implements SetNXer.
func (m *Memory) SetNX(_ context.Context, key string, value []byte, ttl time.Duration) (bool, error) {
	if key == "" {
		return false, ErrEmptyKey
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if e, ok := m.items[key]; ok && !e.expired(now) {
		return false, nil
	}
	e := entry{value: append([]byte(nil), value...)}
	if ttl > 0 {
		e.expires = now.Add(ttl)
	}
	m.store(now, key, e)
	return true, nil
}

// Delete implements Store.
func (m *Memory) Delete(_ context.Context, key string) error {
	if key == "" {
		return ErrEmptyKey
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.items, key)
	return nil
}

func (e entry) expired(now time.Time) bool { return !e.expires.IsZero() && !now.Before(e.expires) }

// Take implements Store.
func (m *Memory) Take(_ context.Context, key string) ([]byte, bool, error) {
	if key == "" {
		return nil, false, ErrEmptyKey
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.items[key]
	if !ok {
		return nil, false, nil
	}
	delete(m.items, key)
	if e.expired(m.now()) {
		return nil, false, nil
	}
	return e.value, true, nil
}

// Replace implements Store.
func (m *Memory) Replace(_ context.Context, key string, value []byte) (bool, error) {
	if key == "" {
		return false, ErrEmptyKey
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.items[key]
	if !ok || e.expired(m.now()) {
		delete(m.items, key)
		return false, nil
	}
	e.value = append([]byte(nil), value...)
	m.items[key] = e
	return true, nil
}
