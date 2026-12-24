// Experimental: this package is not covered by the v1 compatibility promise
// (docs/COMPATIBILITY.md, section 3) and may change in any release. It was
// internal until a reverse proxy (the API gateway port) needed it.
//
// Package resilience makes outbound HTTP calls survive a flaky peer: per-attempt
// timeouts, bounded retries for idempotent methods (GET, HEAD) with jittered
// backoff, and a circuit breaker that stops sending to a peer that keeps
// failing. [Client] wraps an *http.Client (svcclient is built on it);
// [RoundTripper] wraps an http.RoundTripper, which is what a reverse proxy
// (httputil.ReverseProxy.Transport) needs.
//
// Both count a 5xx answer as a failure of the peer. A request its own caller
// cancels counts neither for nor against the peer. They differ in what the
// caller sees afterwards, see [WithUpstream5xxPassthrough]. Every breaker is
// owned by the Client or RoundTripper that made it and is read with Stats; there
// is no package-level registry.
package resilience

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand"
	"net/http"
	"sync"
	"time"

	"github.com/sony/gobreaker/v2"
)

// cancelReadCloser invokes its cancel function exactly once when the response
// body is closed. This lets a per-attempt request context stay alive for the
// full lifetime of the body read (including streamed responses such as SSE)
// instead of being cancelled the moment the execute closure returns, while
// still guaranteeing eventual resource release on Close or on error paths.
//
// It never caps the body on its own: limit <= 0 streams the whole body (the
// gateway reverse-proxy path, including SSE and file downloads). A positive
// limit is an explicit per-caller cap; reading past it fails with
// ErrResponseTooLarge instead of ending in a clean EOF, so a caller can never
// mistake a truncated body for a complete one.
type cancelReadCloser struct {
	rc         io.ReadCloser
	limit      int64
	read       int64
	cancelOnce sync.Once
	cancel     context.CancelFunc
}

// ErrResponseTooLarge is returned by a response body read that passes the
// cap set with Client.WithMaxResponseBytes.
var ErrResponseTooLarge = errors.New("resilience: response body exceeds the configured limit")

func newCancelReadCloser(rc io.ReadCloser, cancel context.CancelFunc, limit int64) *cancelReadCloser {
	return &cancelReadCloser{rc: rc, limit: limit, cancel: cancel}
}

func (c *cancelReadCloser) Read(p []byte) (int, error) {
	if c.limit <= 0 {
		return c.rc.Read(p)
	}
	if c.read > c.limit {
		return 0, ErrResponseTooLarge
	}
	// Read at most one byte past the limit: enough to detect an oversized
	// body without consuming more of it.
	if room := c.limit + 1 - c.read; int64(len(p)) > room {
		p = p[:room]
	}
	n, err := c.rc.Read(p)
	c.read += int64(n)
	if c.read > c.limit {
		return n - int(c.read-c.limit), ErrResponseTooLarge
	}
	return n, err
}

func (c *cancelReadCloser) Close() error {
	err := c.rc.Close()
	c.cancelOnce.Do(c.cancel)
	return err
}

// BreakerStats is the state of one circuit breaker, for a health endpoint.
type BreakerStats struct {
	Name                string `json:"name"`
	State               string `json:"state"` // closed, open or half-open
	Failures            uint32 `json:"failures"`
	ConsecutiveFailures uint32 `json:"consecutive_failures"`
	Successes           uint32 `json:"successes"`
}

// UpstreamStatusError is the error of a call whose final answer was a 5xx
// status. The response body has been closed. The peer is counted as failing.
type UpstreamStatusError struct{ Status int }

func (e *UpstreamStatusError) Error() string { return fmt.Sprintf("HTTP status %d", e.Status) }

// callerGoneError marks an attempt that ended because the caller cancelled its
// own request. It stays inside this package: do returns the wrapped error.
type callerGoneError struct{ err error }

func (e *callerGoneError) Error() string { return e.err.Error() }
func (e *callerGoneError) Unwrap() error { return e.err }

// Option changes how a RoundTripper treats answers.
type Option func(*core)

// WithUpstream5xxPassthrough hands the final 5xx response of the peer to the
// caller unchanged (status, headers, open body) instead of an
// *UpstreamStatusError. The breaker still counts it as a failure and the retry
// policy is unchanged: it applies only to the last attempt. A reverse proxy
// wants this, so its client sees the peer's own answer (for example a 503
// with a JSON body) instead of a fabricated 502.
func WithUpstream5xxPassthrough() Option { return func(c *core) { c.passthrough = true } }

// core is the retry loop and the breaker shared by Client and RoundTripper.
type core struct {
	breaker          *gobreaker.CircuitBreaker[*http.Response]
	name             string
	maxRetries       int
	initialBackoff   time.Duration
	maxBackoff       time.Duration
	attemptTimeout   time.Duration
	maxResponseBytes int64 // 0: no cap
	passthrough      bool
}

func newCore(name string, maxRetries int, attemptTimeout time.Duration) *core {
	return &core{
		name: name,
		breaker: gobreaker.NewCircuitBreaker[*http.Response](gobreaker.Settings{
			Name:        name,
			MaxRequests: 3, // consecutive successes needed in half-open state to close
			Interval:    10 * time.Second,
			Timeout:     15 * time.Second, // cooldown period in open state
			ReadyToTrip: func(counts gobreaker.Counts) bool {
				return counts.ConsecutiveFailures >= 5
			},
			// Neither a failure nor a success: a client that hangs up says
			// nothing about the peer. Counted as failures, five aborted
			// requests would shut the peer off for everyone else.
			IsExcluded: func(err error) bool {
				var gone *callerGoneError
				return errors.As(err, &gone)
			},
			OnStateChange: func(name string, from, to gobreaker.State) {
				log.Printf("[SECURITY EVENT / DOWNSTREAM DEGRADED] Circuit breaker %s transitioned from %s to %s", name, from.String(), to.String())
			},
		}),
		maxRetries:     maxRetries,
		initialBackoff: 100 * time.Millisecond,
		maxBackoff:     1 * time.Second,
		attemptTimeout: attemptTimeout,
	}
}

// Stats is the state of the breaker.
func (c *core) Stats() BreakerStats {
	counts := c.breaker.Counts()
	return BreakerStats{
		Name:                c.name,
		State:               c.breaker.State().String(),
		Failures:            counts.TotalFailures,
		ConsecutiveFailures: counts.ConsecutiveFailures,
		Successes:           counts.TotalSuccesses,
	}
}

func backoffWithJitter(attempt int, initialBackoff, maxBackoff time.Duration) time.Duration {
	temp := float64(initialBackoff) * math.Pow(2, float64(attempt))
	if temp > float64(maxBackoff) {
		temp = float64(maxBackoff)
	}
	// Jitter: 50% to 150% of the backoff value
	// #nosec G404 //nolint:gosec -- math/rand is appropriate for network retry backoff jitter, cryptographic randomness is not needed
	jitter := 0.5 + rand.Float64()
	return time.Duration(temp * jitter)
}

// do sends req through send under the breaker, retrying GET and HEAD.
func (c *core) do(req *http.Request, send func(*http.Request) (*http.Response, error)) (*http.Response, error) {
	isIdempotent := req.Method == http.MethodGet || req.Method == http.MethodHead
	maxAttempts := 1
	if isIdempotent && c.maxRetries > 0 {
		maxAttempts = c.maxRetries + 1
	}

	var lastResp *http.Response
	var lastErr error

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			backoff := backoffWithJitter(attempt-1, c.initialBackoff, c.maxBackoff)
			select {
			case <-req.Context().Done():
				return nil, req.Context().Err()
			case <-time.After(backoff):
			}
		}

		lastResp, lastErr = c.breaker.Execute(func() (*http.Response, error) {
			var reqClone *http.Request
			if attempt > 0 {
				reqClone = req.Clone(req.Context())
			} else {
				reqClone = req
			}

			// Bound only the time-to-response-headers with the per-attempt
			// timeout. A context.WithTimeout deadline would keep ticking while
			// the caller reads the body and truncate streamed responses (SSE)
			// mid-flight, so the cancellation is driven by a stoppable timer
			// instead and ownership of cancel moves to the body wrapper below.
			timeoutCtx, cancel := context.WithCancel(reqClone.Context())
			timer := time.AfterFunc(c.attemptTimeout, cancel)

			reqClone = reqClone.WithContext(timeoutCtx)
			resp, err := send(reqClone)
			if err != nil {
				timer.Stop()
				cancel()
				// Cancelled by the caller, not by the attempt timer. A caller's
				// deadline still counts against the peer: it was too slow.
				if errors.Is(req.Context().Err(), context.Canceled) {
					return nil, &callerGoneError{err: err}
				}
				return nil, err
			}

			// Headers received: disarm the per-attempt timer. The body now
			// lives under the caller's original request context; cancel fires
			// when the body is closed (or immediately on any error path).
			// Protocol upgrades (101 Switching Protocols / WebSockets) must NOT
			// have their body wrapped, as httputil.ReverseProxy requires the
			// underlying io.ReadWriteCloser for bidirectional streaming.
			timer.Stop()
			if resp.StatusCode != http.StatusSwitchingProtocols {
				resp.Body = newCancelReadCloser(resp.Body, cancel, c.maxResponseBytes)
			}

			if resp.StatusCode >= 500 {
				return resp, &UpstreamStatusError{Status: resp.StatusCode}
			}
			return resp, nil
		})

		if lastErr == nil {
			return lastResp, nil
		}
		var gone *callerGoneError
		if errors.As(lastErr, &gone) {
			return nil, gone.err
		}
		var upstream *UpstreamStatusError
		if errors.As(lastErr, &upstream) {
			// The peer answered 5xx. The next attempt runs when there is one
			// left; on the last one the caller gets the answer or the error.
			if attempt == maxAttempts-1 && c.passthrough {
				// The body is still open and readable; the breaker already
				// counted the 5xx.
				return lastResp, nil
			}
			if lastResp != nil && lastResp.Body != nil {
				_ = lastResp.Body.Close()
			}
			if attempt == maxAttempts-1 {
				return nil, lastErr
			}
			continue
		}
		if lastResp != nil && lastResp.Body != nil {
			_ = lastResp.Body.Close()
		}
		if errors.Is(lastErr, gobreaker.ErrOpenState) || errors.Is(lastErr, gobreaker.ErrTooManyRequests) {
			break
		}
	}

	return nil, lastErr
}

// Client sends requests with an *http.Client under the retry loop and the
// breaker.
type Client struct {
	*core
	client *http.Client
}

// NewClient wraps client. name labels the breaker. maxRetries counts retries
// of GET and HEAD after the first attempt (other methods are never retried);
// attemptTimeout bounds the time to the response headers of each attempt.
func NewClient(client *http.Client, name string, maxRetries int, attemptTimeout time.Duration) *Client {
	return &Client{core: newCore(name, maxRetries, attemptTimeout), client: client}
}

// WithMaxResponseBytes caps every response body read through this client at
// n bytes (n <= 0 removes the cap). Use it for service-to-service calls whose
// body is read fully into memory; reading past n fails with
// ErrResponseTooLarge. It returns c for chaining.
func (c *Client) WithMaxResponseBytes(n int64) *Client {
	c.maxResponseBytes = n
	return c
}

// Do sends req. A final 5xx answer is an *UpstreamStatusError (its body
// closed).
func (c *Client) Do(req *http.Request) (*http.Response, error) {
	return c.core.do(req, func(r *http.Request) (*http.Response, error) {
		// #nosec G704 //nolint:gosec -- Resilience client is a generic wrapper executing caller-supplied requests, SSRF is not applicable here
		return c.client.Do(r)
	})
}

// RoundTripper is an http.RoundTripper with the retry loop and the breaker, for
// httputil.ReverseProxy.Transport or an http.Client.
type RoundTripper struct {
	*core
	underlying http.RoundTripper
}

// NewRoundTripper wraps underlying. name labels the breaker; maxRetries and
// attemptTimeout are as in NewClient. Bodies are streamed without a cap.
func NewRoundTripper(underlying http.RoundTripper, name string, maxRetries int, attemptTimeout time.Duration, opts ...Option) *RoundTripper {
	c := newCore(name, maxRetries, attemptTimeout)
	for _, o := range opts {
		o(c)
	}
	return &RoundTripper{core: c, underlying: underlying}
}

// RoundTrip implements http.RoundTripper. Without WithUpstream5xxPassthrough a
// final 5xx answer is an *UpstreamStatusError and no response, as the
// interface requires of an error.
func (rt *RoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return rt.core.do(req, rt.underlying.RoundTrip)
}
