package ratelimit

import (
	"context"
	"time"
)

// Outcome is what a limiter decided for one request.
type Outcome int

const (
	// Allow: the request is within the limit and was counted.
	Allow Outcome = iota
	// Limited: the key is over the limit; retry after Decision.Wait.
	Limited
	// Unavailable: the limiter could not run (no store, or the store
	// failed). The request must be denied (fail closed), but the service
	// is at fault, not the client: answer 503, not 429.
	Unavailable
)

// String returns "allow", "limited" or "unavailable".
func (o Outcome) String() string {
	switch o {
	case Allow:
		return "allow"
	case Limited:
		return "limited"
	case Unavailable:
		return "unavailable"
	default:
		return "unknown"
	}
}

// unavailableWait is the retry hint when the limiter cannot run; it is the
// same 30 s that CheckAndRecord fails closed with.
const unavailableWait = 30 * time.Second

// Decision is the answer of RateLimiter.Decide.
type Decision struct {
	Outcome Outcome
	// Wait is how long the client should wait before retrying: 0 for
	// Allow, the remaining lockout for Limited, 30 s for Unavailable.
	Wait time.Duration
	// Err says why the limiter was Unavailable: ErrNoStore, or the
	// store's error. It is nil for Allow and Limited. It is for server
	// logs only; never send it to the client.
	Err error
}

// Allowed reports whether the request may proceed. Only Allow does:
// Limited and Unavailable both deny.
func (d Decision) Allowed() bool { return d.Outcome == Allow }

// Decide counts one event for key and answers Allow, Limited (with the
// time to wait) or Unavailable (no store, or the store failed; the request
// is denied). It saves callers from mapping CheckAndRecordDetailed by hand
// and, unlike it, reports a failing store as Unavailable rather than as
// Limited. An empty key is always allowed. Decide does not log: log
// Decision.Err where you answer the request (httpx.WriteDecision does).
func (rl *RateLimiter) Decide(key string) Decision {
	if key == "" {
		return Decision{Outcome: Allow}
	}
	if rl == nil || rl.store == nil {
		return Decision{Outcome: Unavailable, Wait: unavailableWait, Err: ErrNoStore}
	}
	r, err := call(func(ctx context.Context) (Result, error) {
		return rl.store.Allow(ctx, storeKey(rl.prefix, key), rl.policy)
	})
	if err != nil {
		return Decision{Outcome: Unavailable, Wait: unavailableWait, Err: err}
	}
	if r.Locked {
		return Decision{Outcome: Limited, Wait: r.RetryAfter}
	}
	return Decision{Outcome: Allow}
}
