package httpx

import (
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/omarmaarouf18/weft/kit/ratelimit"
)

// ErrCodeRateLimited is the stable machine code of a 429 answer.
const ErrCodeRateLimited = "rate_limited"

// RateLimit is middleware that asks l for every request, keyed by key(r)
// (GetIP when key is nil), and answers it with WriteDecision when it is
// not allowed: 429 with Retry-After when limited, 503 with Retry-After
// when the limiter cannot run. An empty key is never limited, so key can
// return "" to exempt a request. A nil l fails closed with 503, like a
// limiter without a store: a limiter that was never built must not turn
// limiting off unnoticed. To run without a limit, leave this middleware
// out.
func RateLimit(l *ratelimit.RateLimiter, key func(*http.Request) string) Middleware {
	if key == nil {
		key = GetIP
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if WriteDecision(w, r, l.Decide(key(r))) {
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// WriteDecision writes the answer for a denied ratelimit.Decision and
// reports whether it wrote one. For Allow it writes nothing and returns
// false, so a handler limiting by its own key reads:
//
//	if httpx.WriteDecision(w, r, limiter.Decide("send:"+userID)) {
//		return
//	}
//
// Limited answers 429 {"error":"too many requests","code":"rate_limited"};
// Unavailable answers 503 through WriteSafeError (the cause is logged
// with the request id, never sent). Both set Retry-After in whole
// seconds, rounded up.
func WriteDecision(w http.ResponseWriter, r *http.Request, d ratelimit.Decision) bool {
	switch d.Outcome {
	case ratelimit.Allow:
		return false
	case ratelimit.Limited:
		w.Header().Set("Retry-After", retryAfter(d.Wait))
		WriteJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many requests", "code": ErrCodeRateLimited})
	default:
		w.Header().Set("Retry-After", retryAfter(d.Wait))
		WriteSafeError(w, r, http.StatusServiceUnavailable, ErrCodeUnavailable,
			"rate limiter unavailable, please try again later", d.Err)
	}
	return true
}

// retryAfter renders d as Retry-After seconds, rounded up, at least 1.
func retryAfter(d time.Duration) string {
	s := int64(math.Ceil(d.Seconds()))
	if s < 1 {
		s = 1
	}
	return strconv.FormatInt(s, 10)
}
