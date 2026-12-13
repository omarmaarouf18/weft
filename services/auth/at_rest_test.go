package main

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// recordingKV keeps every key and value written through it.
type recordingKV struct {
	KV
	mu      sync.Mutex
	written []string
}

func (r *recordingKV) Set(ctx context.Context, key, val string, ttl time.Duration) error {
	r.mu.Lock()
	r.written = append(r.written, key, val)
	r.mu.Unlock()
	return r.KV.Set(ctx, key, val, ttl)
}

func (r *recordingKV) Keep(ctx context.Context, key, val string) error {
	r.mu.Lock()
	r.written = append(r.written, key, val)
	r.mu.Unlock()
	return r.KV.Keep(ctx, key, val)
}

// TestTheStoreHoldsNoUsableCode: one-time codes and refresh tokens reach the
// shared store only as keyed hashes, so a copy of the store (a backup, a
// replica, a memory dump) cannot be used to sign in.
func TestTheStoreHoldsNoUsableCode(t *testing.T) {
	h := newHarness(t)
	rec := &recordingKV{KV: h.a.kv}
	h.a.kv = rec

	dest := "alice@example.com"
	if st, _ := h.do("POST", "/auth/otp/request", "", map[string]string{"channel": "email", "destination": dest}); st != 202 {
		t.Fatalf("request: %d", st)
	}
	code := h.cap.code(t, dest)
	st, out := h.do("POST", "/auth/otp/verify", "", map[string]string{"channel": "email", "destination": dest, "code": code})
	if st != 200 {
		t.Fatalf("verify: %d %v", st, out)
	}
	refresh := out["refresh_token"].(string)
	st, out = h.do("POST", "/auth/refresh", "", map[string]string{"refresh_token": refresh})
	if st != 200 {
		t.Fatalf("refresh: %d %v", st, out)
	}
	secrets := map[string]string{
		"one-time code":     code,
		"refresh token":     refresh,
		"new refresh token": out["refresh_token"].(string),
		"access token":      out["access_token"].(string),
	}

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.written) == 0 {
		t.Fatal("nothing was written to the store; the test is not looking at the right one")
	}
	for _, w := range rec.written {
		for name, secret := range secrets {
			if strings.Contains(w, secret) {
				t.Errorf("the store holds the %s in %q", name, w)
			}
		}
	}
}
