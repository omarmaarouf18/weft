package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/omarmaarouf18/weft/kit/ratelimit"
)

// outageLimits is a working limiter store until down is set.
type outageLimits struct {
	ratelimit.Store
	down atomic.Bool
}

func (s *outageLimits) Allow(ctx context.Context, key string, p ratelimit.Policy) (ratelimit.Result, error) {
	if s.down.Load() {
		return ratelimit.Result{}, errors.New("dial tcp 10.0.0.7:6379: connection refused")
	}
	return s.Store.Allow(ctx, key, p)
}

// An outage of the limiter store denies, but as an outage and not as if the
// client had sent too much: 503 over HTTP, service_unavailable in a frame.
func TestLimiterOutageIsNotTooManyRequests(t *testing.T) {
	limits := &outageLimits{Store: ratelimit.NewMemoryStore(ratelimit.MemoryStoreOptions{})}
	e := newEnvLimits(t, limits)
	e.f.jobs["j1"] = map[string]string{"owner_id": "owner", "user_id": "cust", "status": "in_progress"}
	tok := e.token("cust")
	conn, _, err := e.dial(bearer(tok))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	sendFrame(t, conn, map[string]string{"action": "subscribe", "channel": "job:j1"})
	if f := readFrame(t, conn); f["type"] != "subscribed" {
		t.Fatalf("subscribe: %v", f)
	}

	limits.down.Store(true)
	for _, frame := range []map[string]string{
		{"action": "subscribe", "channel": "job:j1"},
		{"action": "message", "channel": "job:j1", "content": "hello"},
	} {
		sendFrame(t, conn, frame)
		if f := readFrame(t, conn); f["error"] != "service_unavailable" || strings.Contains(fmt.Sprint(f), "10.0.0.7") {
			t.Errorf("%s: %v, want service_unavailable", frame["action"], f)
		}
	}
	if h, _ := e.store.History(context.Background(), "job:j1", 10); len(h) != 0 {
		t.Errorf("a message passed a limiter that is down: %v", h)
	}
	if _, resp, err := e.dial(bearer(tok)); err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "30" {
		t.Errorf("connect: %v %v, want 503 with Retry-After", resp, err)
	}
	for _, m := range []string{"POST /chat/tickets", "GET /chat/tickets/mine"} {
		method, path, _ := strings.Cut(m, " ")
		st, out, hdr := e.do(method, path, map[string]string{"context_id": "job:j1"}, "Authorization", "Bearer "+tok)
		if st != http.StatusServiceUnavailable || hdr.Get("Retry-After") != "30" || out["code"] != "service_unavailable" {
			t.Errorf("%s: %d %v, want 503 with Retry-After", m, st, out)
		}
	}
}

// A real limit hit keeps the answers clients know.
func TestLimitHitKeepsItsAnswers(t *testing.T) {
	e := newEnv(t)
	tok := e.token("cust")
	conn, _, err := e.dial(bearer(tok))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var last map[string]any
	for range 31 {
		sendFrame(t, conn, map[string]string{"action": "subscribe", "channel": "job:none"})
		last = readFrame(t, conn)
	}
	if last["error"] != "rate_limited" || !strings.HasPrefix(fmt.Sprint(last["message"]), "subscribe rate limit exceeded; retry in ") {
		t.Errorf("31st subscribe: %v, want rate_limited", last)
	}
	for i := range 5 {
		if st, out, _ := e.do("GET", "/chat/tickets/mine", nil, "Authorization", "Bearer "+tok); st != http.StatusOK {
			t.Fatalf("request %d: %d %v", i+1, st, out)
		}
	}
	st, out, hdr := e.do("GET", "/chat/tickets/mine", nil, "Authorization", "Bearer "+tok)
	if st != http.StatusTooManyRequests || hdr.Get("Retry-After") == "" || !strings.HasPrefix(fmt.Sprint(out["error"]), "too many requests, locked out for ") {
		t.Errorf("6th request: %d %v", st, out)
	}
}
