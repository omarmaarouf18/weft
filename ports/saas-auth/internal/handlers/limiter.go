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
)

const (
	reviewerPrefix   = "auth:reviewer:"
	reviewerGlobal   = "auth:reviewer:global"
	limiterFailClose = 5 * time.Minute
	limiterTimeout   = 2 * time.Second
)

// RateLimiter bundles the limiters of auth-service. Every one denies when the
// store is missing or fails (fail closed).
type RateLimiter struct {
	ipLimiter      *ratelimit.AuthRateLimiter
	emailLimiter   *ratelimit.AuthRateLimiter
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
		ipLimiter:      ratelimit.NewAuthRateLimiter(store, "auth:ip"),
		emailLimiter:   ratelimit.NewAuthRateLimiter(store, "auth:email"),
		generalLimiter: ratelimit.NewRateLimiter(store, 30, time.Minute, "auth:employees"),
		store:          store,
		log:            log,
		globalPolicy:   globalPolicy,
	}
}

// CheckAndRecord counts a hit against the general sliding window and reports
// whether the key is limited, with the time left.
func (rl *RateLimiter) CheckAndRecord(key string) (bool, time.Duration) {
	if key == "" || rl == nil {
		return false, 0
	}
	return rl.generalLimiter.CheckAndRecord(key)
}

func (rl *RateLimiter) getLimiter(key string) *ratelimit.AuthRateLimiter {
	if strings.Contains(key, "@") {
		return rl.emailLimiter
	}
	return rl.ipLimiter
}

// IsLocked reports whether a key (email or IP) is locked out, and for how long.
func (rl *RateLimiter) IsLocked(key string) (bool, time.Duration) {
	if key == "" {
		return false, 0
	}
	return rl.getLimiter(key).IsLocked(key)
}

// RecordFailure records a failure for a key and returns the lockout it caused.
func (rl *RateLimiter) RecordFailure(key string) time.Duration {
	if key == "" {
		return 0
	}
	return rl.getLimiter(key).RecordFailure(key)
}

// Reset forgets the failures of a key after a successful sign-in.
func (rl *RateLimiter) Reset(key string) {
	if key == "" {
		return
	}
	rl.getLimiter(key).Reset(key)
}

// IsReviewerLocked reports whether a reviewer key (IP or token hash) is locked out.
func (rl *RateLimiter) IsReviewerLocked(key string) (bool, time.Duration) {
	if key == "" {
		return false, 0
	}
	return rl.locked(reviewerPrefix + key)
}

// RecordReviewerFailure records a reviewer sign-in failure and returns the
// lockout it caused.
func (rl *RateLimiter) RecordReviewerFailure(key string) time.Duration {
	if key == "" {
		return 0
	}
	return rl.record(reviewerPrefix+key, reviewerPolicy)
}

// ResetReviewer clears the failures and the lockout of a reviewer key.
func (rl *RateLimiter) ResetReviewer(key string) {
	if key == "" {
		return
	}
	rl.reset(reviewerPrefix + key)
}

// ResetReviewerGlobal clears the global reviewer ceiling.
func (rl *RateLimiter) ResetReviewerGlobal() { rl.reset(reviewerGlobal) }

// SetReviewerGlobalCeiling overrides the ceiling (tests and tuning): threshold
// failures within lockout lock every reviewer sign-in for lockout.
func (rl *RateLimiter) SetReviewerGlobalCeiling(threshold int, lockout time.Duration) {
	if rl == nil || threshold <= 0 || lockout <= 0 {
		return
	}
	rl.globalPolicy = ratelimit.Policy{Limit: threshold - 1, Window: lockout, Lockout: lockout}
}

// IsReviewerGlobalLocked reports whether the global ceiling is engaged.
func (rl *RateLimiter) IsReviewerGlobalLocked() (bool, time.Duration) {
	return rl.locked(reviewerGlobal)
}

// RecordReviewerGlobalFailure counts a failed reviewer sign-in of any client
// and returns the lockout when it reaches the ceiling.
func (rl *RateLimiter) RecordReviewerGlobalFailure() time.Duration {
	return rl.record(reviewerGlobal, rl.globalPolicy)
}

func (rl *RateLimiter) locked(key string) (bool, time.Duration) {
	if rl == nil || rl.store == nil {
		return true, limiterFailClose
	}
	ctx, cancel := context.WithTimeout(context.Background(), limiterTimeout)
	defer cancel()
	d, err := rl.store.Locked(ctx, key)
	if err != nil {
		rl.log.Error("reviewer limiter: lockout check failed, denying", slog.Any("error", err))
		return true, limiterFailClose
	}
	return d > 0, d
}

func (rl *RateLimiter) record(key string, p ratelimit.Policy) time.Duration {
	if rl == nil || rl.store == nil {
		return limiterFailClose
	}
	ctx, cancel := context.WithTimeout(context.Background(), limiterTimeout)
	defer cancel()
	r, err := rl.store.Record(ctx, key, p)
	if err != nil {
		rl.log.Error("reviewer limiter: recording a failure failed, denying", slog.Any("error", err))
		return limiterFailClose
	}
	if !r.Locked {
		return 0
	}
	return r.RetryAfter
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
