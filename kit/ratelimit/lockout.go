package ratelimit

import (
	"log"
	"time"
)

// defaultFailClosed is how long a Lockout denies when it cannot evaluate
// its Policy at all (no store, or a Policy that cannot lock anything).
const defaultFailClosed = 5 * time.Minute

// Lockout locks a key out after repeated failures under a caller-chosen
// Policy. Use it when the fixed policy of AuthRateLimiter does not fit.
//
// Counting follows Policy: Window is not a fixed or sliding period. The
// count of a key is forgotten only after Window passes with no failure, and
// every failure starts that Window again. Failures spaced less than Window
// apart therefore keep adding up for as long as they continue: under
// Policy{Limit: 19, Window: 5 * time.Minute}, one failure every 4 minutes
// locks on the 20th, 76 minutes after the first. Read Limit+1 failures as
// "with no pause of Window or longer between them", never as "within one
// Window". For example:
//
//   - per client: lock for 5 min on the 3rd failure and count again from
//     zero afterwards; failures are forgotten after a day without one:
//     Policy{Limit: 2, Window: 24 * time.Hour, Lockout: 5 * time.Minute};
//   - global ceiling: lock every caller for 5 min on the 20th failure of
//     any client, counted until 5 min pass with no failure:
//     Policy{Limit: 19, Window: 5 * time.Minute, Lockout: 5 * time.Minute},
//     used with one fixed key such as "all".
//
// A global ceiling trades availability for protection: anyone who can make
// Limit+1 failing attempts, from any address and at any pace that never
// pauses for Window, locks the endpoint for every client, legitimate ones
// included, and can keep it locked by repeating that after each lockout.
// Use it only where a full stop of that endpoint is acceptable, alert on
// it, and keep a way in that does not depend on it (Reset clears it by hand).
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
