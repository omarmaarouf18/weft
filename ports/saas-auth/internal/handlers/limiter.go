package handlers

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/ratelimit"
)

// Reviewer console sign-in: the third failed attempt of a client locks it
// for five minutes and its counter starts again, so a client that waits is
// never locked for longer. A separate ceiling over all clients locks every
// reviewer sign-in for five minutes after 20 failures in five minutes.
var (
	reviewerPolicy = ratelimit.Policy{Limit: 2, Window: 24 * time.Hour, Lockout: 5 * time.Minute}
	globalPolicy   = ratelimit.Policy{Limit: 19, Window: 5 * time.Minute, Lockout: 5 * time.Minute}
	// ipCeilingPolicy bounds the failures of one address over all accounts,
	// whatever succeeds in between. It is far above the per-address lockout
	// because many customers can share one address (mobile carriers).
	ipCeilingPolicy = ratelimit.Policy{Limit: 50, Window: 15 * time.Minute, Lockout: 15 * time.Minute, FixedWindow: true}
)

const (
	ipPrefix       = "auth:ip"
	emailPrefix    = "auth:email"
	codePrefix     = "auth:code"
	ceilingPrefix  = "auth:ipceiling"
	reviewerPrefix = "auth:reviewer"
	reviewerGlobal = "global"
	limiterTimeout = 2 * time.Second
	// unavailableWait is the Retry-After of a 503 while the store is down, the
	// same as the kit's.
	unavailableWait = 30 * time.Second
)

// RateLimiter bundles the limiters of auth-service. Every one denies when the
// store is missing or fails (fail closed).
type RateLimiter struct {
	ipLimiter      *ratelimit.AuthRateLimiter
	emailLimiter   *ratelimit.AuthRateLimiter
	codeLimiter    *ratelimit.AuthRateLimiter
	generalLimiter *ratelimit.RateLimiter
	store          ratelimit.Store
	log            *slog.Logger

	globalPolicy ratelimit.Policy
}

// NewRateLimiter builds the limiters on store (nil denies everything).
func NewRateLimiter(store ratelimit.Store, log *slog.Logger) *RateLimiter {
	if log == nil {
		log = slog.Default()
	}
	return &RateLimiter{
		ipLimiter:      ratelimit.NewAuthRateLimiter(store, ipPrefix),
		emailLimiter:   ratelimit.NewAuthRateLimiter(store, emailPrefix),
		codeLimiter:    ratelimit.NewAuthRateLimiter(store, codePrefix),
		generalLimiter: ratelimit.NewRateLimiter(store, 30, time.Minute, "auth:employees"),
		store:          store,
		log:            log,
		globalPolicy:   globalPolicy,
	}
}

// Count counts a hit against the general sliding window and decides about it.
func (rl *RateLimiter) Count(key string) ratelimit.Decision {
	if rl == nil {
		return (*ratelimit.RateLimiter)(nil).Decide(key)
	}
	return rl.generalLimiter.Decide(key)
}

func (rl *RateLimiter) getLimiter(key string) *ratelimit.AuthRateLimiter {
	if strings.Contains(key, "@") {
		return rl.emailLimiter
	}
	return rl.ipLimiter
}

// Check decides whether a key (email or IP) may go on: Limited while it is
// locked out, Unavailable when the store cannot say (AuthRateLimiter.IsLocked
// reports both as locked). It reads the lockout getLimiter(key) records and,
// for an address, the ceiling RecordFailure counts.
func (rl *RateLimiter) Check(key string) ratelimit.Decision {
	if strings.Contains(key, "@") {
		return rl.locked(emailPrefix, key)
	}
	if d := rl.locked(ipPrefix, key); !d.Allowed() {
		return d
	}
	return rl.locked(ceilingPrefix, key)
}

// RecordFailure records a failure for a key and returns the lockout it caused.
func (rl *RateLimiter) RecordFailure(key string) time.Duration {
	if key == "" {
		return 0
	}
	if !strings.Contains(key, "@") {
		rl.record(ceilingPrefix+":"+key, ipCeilingPolicy)
	}
	return rl.getLimiter(key).RecordFailure(key)
}

// Reset forgets the failures of a key after a successful sign-in. It leaves
// the ceiling of an address and the wrong codes of an account alone: someone
// who guesses passwords can sign in to an account of their own in between, and
// someone who guesses codes knows the password.
func (rl *RateLimiter) Reset(key string) {
	if key == "" {
		return
	}
	rl.getLimiter(key).Reset(key)
}

// CheckCode decides whether another one-time code may be tried for an account.
func (rl *RateLimiter) CheckCode(email string) ratelimit.Decision {
	return rl.locked(codePrefix, email)
}

// RecordCodeFailure counts a wrong one-time code of an account.
func (rl *RateLimiter) RecordCodeFailure(email string) {
	if email != "" {
		rl.codeLimiter.RecordFailure(email)
	}
}

// ResetCode forgets the wrong codes of an account. Only a correct code may
// call it: a correct password proves nothing about the code.
func (rl *RateLimiter) ResetCode(email string) {
	if email != "" {
		rl.codeLimiter.Reset(email)
	}
}

// CheckReviewer decides whether a reviewer key (IP or token hash) may sign in.
func (rl *RateLimiter) CheckReviewer(key string) ratelimit.Decision {
	return rl.locked(reviewerPrefix, key)
}

// RecordReviewerFailure records a reviewer sign-in failure and decides whether
// the key is locked out by it.
func (rl *RateLimiter) RecordReviewerFailure(key string) ratelimit.Decision {
	if key == "" {
		return ratelimit.Decision{}
	}
	return rl.record(reviewerPrefix+":"+key, reviewerPolicy)
}

// ResetReviewer clears the failures and the lockout of a reviewer key.
func (rl *RateLimiter) ResetReviewer(key string) {
	if key == "" {
		return
	}
	rl.reset(reviewerPrefix + ":" + key)
}

// ResetReviewerGlobal clears the global reviewer ceiling.
func (rl *RateLimiter) ResetReviewerGlobal() { rl.reset(reviewerPrefix + ":" + reviewerGlobal) }

// SetReviewerGlobalCeiling overrides the ceiling (tests and tuning): threshold
// failures within lockout lock every reviewer sign-in for lockout.
func (rl *RateLimiter) SetReviewerGlobalCeiling(threshold int, lockout time.Duration) {
	if rl == nil || threshold <= 0 || lockout <= 0 {
		return
	}
	rl.globalPolicy = ratelimit.Policy{Limit: threshold - 1, Window: lockout, Lockout: lockout}
}

// CheckReviewerGlobal decides whether the global ceiling lets a sign-in go on.
func (rl *RateLimiter) CheckReviewerGlobal() ratelimit.Decision {
	return rl.locked(reviewerPrefix, reviewerGlobal)
}

// RecordReviewerGlobalFailure counts a failed reviewer sign-in of any client
// and decides whether it reached the ceiling.
func (rl *RateLimiter) RecordReviewerGlobalFailure() ratelimit.Decision {
	if rl == nil {
		return unavailable(ratelimit.ErrNoStore)
	}
	return rl.record(reviewerPrefix+":"+reviewerGlobal, rl.globalPolicy)
}

// unavailable is the decision of a limiter whose store failed: it denies.
func unavailable(err error) ratelimit.Decision {
	return ratelimit.Decision{Outcome: ratelimit.Unavailable, Wait: unavailableWait, Err: err}
}

func (rl *RateLimiter) locked(prefix, key string) ratelimit.Decision {
	if key == "" {
		return ratelimit.Decision{}
	}
	if rl == nil || rl.store == nil {
		return unavailable(ratelimit.ErrNoStore)
	}
	ctx, cancel := context.WithTimeout(context.Background(), limiterTimeout)
	defer cancel()
	d, err := rl.store.Locked(ctx, prefix+":"+key)
	if err != nil {
		return unavailable(err)
	}
	if d > 0 {
		return ratelimit.Decision{Outcome: ratelimit.Limited, Wait: d}
	}
	return ratelimit.Decision{}
}

func (rl *RateLimiter) record(key string, p ratelimit.Policy) ratelimit.Decision {
	if rl == nil || rl.store == nil {
		return unavailable(ratelimit.ErrNoStore)
	}
	ctx, cancel := context.WithTimeout(context.Background(), limiterTimeout)
	defer cancel()
	r, err := rl.store.Record(ctx, key, p)
	if err != nil {
		return unavailable(err)
	}
	if r.Locked {
		return ratelimit.Decision{Outcome: ratelimit.Limited, Wait: r.RetryAfter}
	}
	return ratelimit.Decision{}
}

func (rl *RateLimiter) reset(key string) {
	if rl == nil || rl.store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), limiterTimeout)
	defer cancel()
	if err := rl.store.Reset(ctx, key); err != nil {
		rl.log.Error("reviewer limiter: reset failed", slog.Any("error", err))
	}
}
