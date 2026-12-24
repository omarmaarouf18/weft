// Package ratelimit protects endpoints from floods and brute force. Two
// limiters cover the usual cases, each a fixed Policy over a Store, and
// Lockout takes any Policy:
//
//   - RateLimiter: N requests per window, then a doubling lockout (30 s up
//     to 5 min) after which the budget restarts.
//   - AuthRateLimiter: failed logins or OTPs; from the 5th failure every
//     further failure locks longer (30 s doubling to 5 min).
//   - Lockout: failures under a caller's Policy, per client or as one
//     global ceiling over all clients (NewLockout).
//
// A key that is an IPv6 address counts as its /64 network: one customer is
// given at least a /64, so counting single addresses would let one machine
// take a new one, and a new budget, for every request. An IPv4 address, plain
// or written as ::ffff:a.b.c.d, counts by itself. A key that holds more than
// the address is used as it is.
//
// Every limiter fails closed: without a Store, or when the Store errors,
// the request is denied. The core provides MemoryStore (one process);
// drivers provide shared stores (drivers/redis).
package ratelimit

import (
	"context"
	"log"
	"net/netip"
	"strings"
	"time"
)

// opTimeout bounds one store call.
const opTimeout = 2 * time.Second

func call[T any](fn func(context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	return fn(ctx)
}

// storeKey is where a limiter keeps key: prefix, then key, with an IPv6
// address widened to its /64 (see the package comment).
func storeKey(prefix, key string) string {
	if strings.Contains(key, ":") {
		if ip, err := netip.ParseAddr(key); err == nil {
			if ip = ip.Unmap().WithZone(""); ip.Is4() {
				key = ip.String()
			} else if n, err := ip.Prefix(64); err == nil {
				key = n.String()
			}
		}
	}
	return prefix + ":" + key
}

// RateLimiter allows limit events per window per key.
type RateLimiter struct {
	store  Store
	policy Policy
	prefix string
}

// NewRateLimiter limits each key to limit events per window. The window
// starts at a key's first event and the count restarts when it ends, so a
// client that stays below the limit is never locked, however long it goes
// on; around the end of a window up to twice limit can pass. prefix keeps
// different limiters apart in a shared store. A nil store fails closed.
func NewRateLimiter(store Store, limit int, window time.Duration, prefix string) *RateLimiter {
	return &RateLimiter{
		store:  store,
		policy: Policy{Limit: limit, Window: window, Lockout: 30 * time.Second, MaxLockout: 5 * time.Minute, FixedWindow: true},
		prefix: prefix,
	}
}

// CheckAndRecord counts one event for key and reports whether it is over
// the limit, with the time to wait. It fails closed: a missing or failing
// store denies the request for 30 s. An empty key is never limited.
func (rl *RateLimiter) CheckAndRecord(key string) (bool, time.Duration) {
	limited, ttl, _ := rl.CheckAndRecordDetailed(key)
	return limited, ttl
}

// CheckAndRecordDetailed is CheckAndRecord plus ErrNoStore when the
// limiter has no store at all, so callers can tell "rate limited" from
// "the limiter could not run". A store error still denies with a nil error.
func (rl *RateLimiter) CheckAndRecordDetailed(key string) (bool, time.Duration, error) {
	if key == "" {
		return false, 0, nil
	}
	if rl == nil || rl.store == nil {
		log.Printf("[SECURITY CRITICAL] rate limiter has no store (FAIL CLOSED)")
		return true, 30 * time.Second, ErrNoStore
	}
	r, err := call(func(ctx context.Context) (Result, error) {
		return rl.store.Allow(ctx, storeKey(rl.prefix, key), rl.policy)
	})
	if err != nil {
		log.Printf("[SECURITY CRITICAL] rate limiter store error (FAIL CLOSED): %v", err)
		return true, 30 * time.Second, nil
	}
	return r.Locked, r.RetryAfter, nil
}

// AuthRateLimiter locks a key after repeated failures, longer each time.
type AuthRateLimiter struct {
	store  Store
	policy Policy
	prefix string
}

// NewAuthRateLimiter builds the failed-attempt limiter (lock from the 5th
// failure, 30 s doubling to 5 min, failures remembered 24 h).
func NewAuthRateLimiter(store Store, prefix string) *AuthRateLimiter {
	return &AuthRateLimiter{
		store:  store,
		policy: Policy{Limit: 4, Window: 24 * time.Hour, Lockout: 30 * time.Second, MaxLockout: 5 * time.Minute, KeepCount: true},
		prefix: prefix,
	}
}

// IsLocked reports whether key is locked and for how long. It fails closed
// (locked for 5 min) when the store is missing or fails.
func (rl *AuthRateLimiter) IsLocked(key string) (bool, time.Duration) {
	if rl == nil {
		return isLocked(nil, "", key, 5*time.Minute)
	}
	return isLocked(rl.store, rl.prefix, key, 5*time.Minute)
}

// RecordFailure counts a failure and returns the lockout it caused (0 when
// still under the limit). It fails closed with 5 min.
func (rl *AuthRateLimiter) RecordFailure(key string) time.Duration {
	if rl == nil {
		return recordFailure(nil, Policy{}, "", key, 5*time.Minute)
	}
	return recordFailure(rl.store, rl.policy, rl.prefix, key, 5*time.Minute)
}

// Reset forgets key's failures (call it after a success).
func (rl *AuthRateLimiter) Reset(key string) {
	if rl != nil {
		reset(rl.store, rl.prefix, key)
	}
}

func isLocked(s Store, prefix, key string, failClosed time.Duration) (bool, time.Duration) {
	if key == "" {
		return false, 0
	}
	if s == nil {
		log.Printf("[SECURITY CRITICAL] lockout limiter has no store (FAIL CLOSED)")
		return true, failClosed
	}
	d, err := call(func(ctx context.Context) (time.Duration, error) { return s.Locked(ctx, storeKey(prefix, key)) })
	if err != nil {
		log.Printf("[SECURITY CRITICAL] lockout check failed (FAIL CLOSED): %v", err)
		return true, failClosed
	}
	return d > 0, d
}

func recordFailure(s Store, p Policy, prefix, key string, failClosed time.Duration) time.Duration {
	if key == "" {
		return 0
	}
	if s == nil {
		log.Printf("[SECURITY CRITICAL] lockout limiter has no store (FAIL CLOSED)")
		return failClosed
	}
	r, err := call(func(ctx context.Context) (Result, error) { return s.Record(ctx, storeKey(prefix, key), p) })
	if err != nil {
		log.Printf("[SECURITY CRITICAL] recording a failure failed (FAIL CLOSED): %v", err)
		return failClosed
	}
	if !r.Locked {
		return 0
	}
	return r.RetryAfter
}

func reset(s Store, prefix, key string) {
	if key == "" || s == nil {
		return
	}
	if _, err := call(func(ctx context.Context) (struct{}, error) { return struct{}{}, s.Reset(ctx, storeKey(prefix, key)) }); err != nil {
		log.Printf("[ERROR] resetting a rate limiter key failed: %v", err)
	}
}
