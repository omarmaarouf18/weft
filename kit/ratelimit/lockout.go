package ratelimit

import (
	"log"
	"time"
)

// defaultFailClosed is how long a Lockout denies when it cannot evaluate
// its Policy at all (no store, or a Policy that cannot lock anything).
const defaultFailClosed = 5 * time.Minute

// Lockout locks a key out after repeated failures under a caller-chosen
// Policy. Use it when the fixed policy of AuthRateLimiter does not fit,
// for example:
//
//   - per client: lock for 5 min on the 3rd failure and count again from
//     zero afterwards: Policy{Limit: 2, Window: 24 * time.Hour, Lockout: 5 * time.Minute};
//   - global ceiling: lock every caller for 5 min after 20 failures of any
//     client within 5 min: Policy{Limit: 19, Window: 5 * time.Minute,
//     Lockout: 5 * time.Minute}, used with one fixed key such as "all".
//
// Like every limiter in this package it fails closed: without a store, when
// the store errors, or when the Policy is invalid, Locked reports locked and
// RecordFailure reports a lockout, for the longest lockout the Policy can
// impose (Lockout or MaxLockout, whichever is larger; 5 min when the Policy
// is invalid). An empty key is never limited, as elsewhere in the package.
type Lockout struct {
	store      Store
	policy     Policy
	prefix     string
	valid      bool
	failClosed time.Duration
}

// NewLockout builds a Lockout over store. prefix keeps it apart from other
// limiters sharing the store; keys are stored as prefix + ":" + key. A nil
// store, or a Policy with Limit < 0, Window <= 0 or Lockout <= 0, makes
// every call fail closed.
func NewLockout(store Store, prefix string, p Policy) *Lockout {
	valid := p.Limit >= 0 && p.Window > 0 && p.Lockout > 0
	failClosed := defaultFailClosed
	if valid {
		failClosed = p.Lockout
		if p.MaxLockout > failClosed {
			failClosed = p.MaxLockout
		}
	} else {
		log.Printf("[SECURITY CRITICAL] lockout %q has an invalid policy %+v (FAIL CLOSED)", prefix, p)
	}
	return &Lockout{store: store, policy: p, prefix: prefix, valid: valid, failClosed: failClosed}
}

// Locked reports whether key is locked out and for how long. It fails
// closed (see Lockout).
func (l *Lockout) Locked(key string) (bool, time.Duration) {
	if key == "" {
		return false, 0
	}
	if l == nil {
		return isLocked(nil, "", key, defaultFailClosed)
	}
	if !l.valid {
		return true, l.failClosed
	}
	return isLocked(l.store, l.prefix, key, l.failClosed)
}

// RecordFailure counts one failure for key, even while it is locked, and
// returns the lockout this failure caused, or 0 while key is still under
// the limit. With KeepCount unset the count restarts after each lockout.
// It fails closed (see Lockout).
func (l *Lockout) RecordFailure(key string) time.Duration {
	if key == "" {
		return 0
	}
	if l == nil {
		return recordFailure(nil, Policy{}, "", key, defaultFailClosed)
	}
	if !l.valid {
		return l.failClosed
	}
	return recordFailure(l.store, l.policy, l.prefix, key, l.failClosed)
}

// Reset forgets key's failures and lifts its lockout (call it after a
// success, or to clear a global ceiling by hand). A store error is logged.
func (l *Lockout) Reset(key string) {
	if l != nil {
		reset(l.store, l.prefix, key)
	}
}
