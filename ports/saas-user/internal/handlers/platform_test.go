package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/ratelimit"
)

// newBare is a UserService that has the kit stores and nothing else: the
// throttle, idempotency and identity helpers need no database.
func newBare() (*UserService, *fakeRedis) {
	f := newFakeRedis()
	return &UserService{
		kv: f.KV, limits: f.Limits,
		gatewayIdentity: "api-gateway",
		internalCallers: []string{"chat-service", "api-gateway"},
	}, f
}

func TestReserveLocation(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UnixMilli()

	t.Run("the first update reserves, a concurrent one is in flight", func(t *testing.T) {
		u, _ := newBare()
		code, last, err := u.reserveLocation(ctx, "job-1", now)
		if err != nil || code != locationReserved || last != 0 {
			t.Fatalf("first = %d %d %v, want reserved", code, last, err)
		}
		code, _, err = u.reserveLocation(ctx, "job-1", now)
		if err != nil || code != locationInFlight {
			t.Fatalf("second while the first is open = %d %v, want in flight", code, err)
		}
		// Another job is independent.
		if code, _, _ := u.reserveLocation(ctx, "job-2", now); code != locationReserved {
			t.Fatalf("other job = %d, want reserved", code)
		}
	})

	t.Run("an update right after an accepted one is too soon and frees the slot", func(t *testing.T) {
		u, _ := newBare()
		if code, _, _ := u.reserveLocation(ctx, "job-1", now); code != locationReserved {
			t.Fatalf("setup: %d", code)
		}
		u.commitLocation("job-1", now)
		code, last, err := u.reserveLocation(ctx, "job-1", now+1000)
		if err != nil || code != locationTooSoon || last != now {
			t.Fatalf("1s later = %d %d %v, want too soon after %d", code, last, err, now)
		}
		// The refusal released the reservation: after the interval it passes.
		code, _, err = u.reserveLocation(ctx, "job-1", now+MinLocationUpdateInterval.Milliseconds()+1)
		if err != nil || code != locationReserved {
			t.Fatalf("after the interval = %d %v, want reserved", code, err)
		}
	})

	t.Run("an update arriving while the accepted one is recorded does not pass", func(t *testing.T) {
		u, f := newBare()
		if code, _, _ := u.reserveLocation(ctx, "job-1", now); code != locationReserved {
			t.Fatalf("setup: %d", code)
		}
		code := -1
		f.KV.FailWhen(func(op, key string) error {
			if key == "loc:lastupdate:job-1" { // commitLocation is about to store the time
				f.KV.FailWhen(nil)
				code, _, _ = u.reserveLocation(ctx, "job-1", now+50)
			}
			return nil
		})
		u.commitLocation("job-1", now)
		if code != locationInFlight {
			t.Fatalf("50ms later, during the commit = %d, want in flight", code)
		}
		if code, _, _ := u.reserveLocation(ctx, "job-1", now+100); code != locationTooSoon {
			t.Fatalf("100ms later = %d, want too soon", code)
		}
	})

	t.Run("releasing a reservation lets the next update in", func(t *testing.T) {
		u, _ := newBare()
		u.reserveLocation(ctx, "job-1", now)
		u.releaseLocation("job-1")
		if code, _, _ := u.reserveLocation(ctx, "job-1", now); code != locationReserved {
			t.Fatalf("after release = %d, want reserved", code)
		}
	})

	t.Run("clearing forgets the last update", func(t *testing.T) {
		u, _ := newBare()
		u.reserveLocation(ctx, "job-1", now)
		u.commitLocation("job-1", now)
		u.clearLocationThrottleState("job-1")
		if code, _, _ := u.reserveLocation(ctx, "job-1", now+1); code != locationReserved {
			t.Fatalf("after clear = %d, want reserved", code)
		}
	})

	t.Run("an unknown answer refuses the update", func(t *testing.T) {
		u, f := newBare()
		f.KV.FailWhen(func(op, key string) error { return errors.New("store down") })
		if _, _, err := u.reserveLocation(ctx, "job-1", now); err == nil {
			t.Fatal("a failing store must fail closed")
		}
		// The failed read released the reservation it had taken.
		f.KV.FailWhen(nil)
		if code, _, err := u.reserveLocation(ctx, "job-1", now); err != nil || code != locationReserved {
			t.Fatalf("after the store came back = %d %v, want reserved", code, err)
		}

		bare := &UserService{}
		if _, _, err := bare.reserveLocation(ctx, "job-1", now); err == nil {
			t.Fatal("no store must fail closed")
		}
	})

	t.Run("exactly one concurrent update wins the reservation", func(t *testing.T) {
		u, _ := newBare()
		var reserved atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if code, _, err := u.reserveLocation(ctx, "job-1", now); err == nil && code == locationReserved {
					reserved.Add(1)
				}
			}()
		}
		wg.Wait()
		if reserved.Load() != 1 {
			t.Fatalf("%d reservations won, want 1", reserved.Load())
		}
	})
}

func TestIdempotencyReservation(t *testing.T) {
	t.Run("the first caller owns the slot, a duplicate conflicts until it saves", func(t *testing.T) {
		u, _ := newBare()
		slot := jobSlot("user-1", "key-1")
		if replay, conflict := u.reserve(slot); replay != "" || conflict {
			t.Fatalf("first = %q %v, want the slot", replay, conflict)
		}
		if replay, conflict := u.reserve(slot); replay != "" || !conflict {
			t.Fatalf("duplicate while pending = %q %v, want conflict", replay, conflict)
		}
		if err := u.save(slot, "job-42"); err != nil {
			t.Fatal(err)
		}
		if replay, conflict := u.reserve(slot); replay != "job-42" || conflict {
			t.Fatalf("duplicate after save = %q %v, want a replay of job-42", replay, conflict)
		}
	})

	t.Run("a failure releases the slot so the retry runs", func(t *testing.T) {
		u, _ := newBare()
		slot := payoutSlot("tenant-1", "key-1")
		u.reserve(slot)
		u.release(slot)
		if replay, conflict := u.reserve(slot); replay != "" || conflict {
			t.Fatalf("after release = %q %v, want the slot", replay, conflict)
		}
	})

	t.Run("keys of different users and kinds do not collide", func(t *testing.T) {
		u, _ := newBare()
		for _, slot := range []string{jobSlot("a", "k"), jobSlot("b", "k"), payoutSlot("a", "k")} {
			if replay, conflict := u.reserve(slot); replay != "" || conflict {
				t.Fatalf("%s = %q %v, want the slot", slot, replay, conflict)
			}
		}
	})

	t.Run("a store failure degrades to no dedupe", func(t *testing.T) {
		u, f := newBare()
		u.limits = failingLimits{}
		_ = f
		if replay, conflict := u.reserve(jobSlot("u", "k")); replay != "" || conflict {
			t.Fatalf("limiter down = %q %v, want to proceed", replay, conflict)
		}
		none := &UserService{}
		if replay, conflict := none.reserve(jobSlot("u", "k")); replay != "" || conflict {
			t.Fatalf("no stores = %q %v, want to proceed", replay, conflict)
		}
	})

	t.Run("the saved result lives 24 hours", func(t *testing.T) {
		u, f := newBare()
		slot := jobSlot("user-1", "ttl")
		u.reserve(slot)
		_ = u.save(slot, "job-1")
		if ttl := f.TTL(slot); ttl != 24*time.Hour {
			t.Fatalf("ttl = %v, want 24h", ttl)
		}
	})
}

// failingLimits is a limiter store that is down.
type failingLimits struct{}

func (failingLimits) Allow(context.Context, string, ratelimit.Policy) (ratelimit.Result, error) {
	return ratelimit.Result{}, errors.New("down")
}
func (failingLimits) Record(context.Context, string, ratelimit.Policy) (ratelimit.Result, error) {
	return ratelimit.Result{}, errors.New("down")
}
func (failingLimits) Locked(context.Context, string) (time.Duration, error) {
	return 0, errors.New("down")
}
func (failingLimits) Reset(context.Context, string) error { return errors.New("down") }

func TestClientIPTrustsOnlyTheGateway(t *testing.T) {
	u, _ := newBare()
	req := func(peer, xff, realIP string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "172.20.0.9:50000"
		if peer != "" {
			setPeerName(r, peer)
		}
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		if realIP != "" {
			r.Header.Set("X-Real-IP", realIP)
		}
		return r
	}
	tests := []struct {
		name string
		r    *http.Request
		want string
	}{
		{"gateway forwards the client", req("api-gateway", "198.51.100.7, 10.0.0.1", ""), "198.51.100.7"},
		{"gateway real ip", req("api-gateway", "", "198.51.100.8"), "198.51.100.8"},
		{"no certificate: headers are noise", req("", "198.51.100.7", "198.51.100.8"), "172.20.0.9"},
		{"another service: headers are noise", req("chat-service", "198.51.100.7", ""), "172.20.0.9"},
		{"gateway without headers: the peer", req("api-gateway", "", ""), "172.20.0.9"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := u.clientIP(tt.r); got != tt.want {
				t.Fatalf("clientIP = %q, want %q", got, tt.want)
			}
		})
	}
	if got := u.clientIP(nil); got != "" {
		t.Fatalf("clientIP(nil) = %q", got)
	}
}

func TestInternalCallerIdentity(t *testing.T) {
	u, _ := newBare()
	tests := []struct {
		peer string
		want bool
	}{
		{"", false},
		{"stranger", false},
		{"api-gateway", false}, // listed, but public traffic carries its certificate
		{"chat-service", true},
	}
	for _, tt := range tests {
		r := httptest.NewRequest("GET", "/", nil)
		if tt.peer != "" {
			setPeerName(r, tt.peer)
		}
		// None of these headers is an identity.
		r.Header.Set("X-Internal-Token", "anything")
		r.Header.Set("X-Gateway-Secret", "anything")
		if got := u.isInternal(r); got != tt.want {
			t.Errorf("isInternal(%q) = %v, want %v", tt.peer, got, tt.want)
		}
	}
}

func TestPeerClientSendsLegacyTokenOnlyWhenConfigured(t *testing.T) {
	var got []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Header.Get("X-Internal-Token")+"|"+r.URL.RequestURI())
		mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	for _, legacy := range []string{"", "old-token"} {
		p := newPeerClient(peerOrNil("auth-service", srv.URL), legacy)
		// The URL's host is ignored: the peer is the configured one.
		req := httptest.NewRequest("GET", "https://elsewhere.example/auth/user?id=u1", nil)
		resp, err := p.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		_ = resp.Body.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"|/auth/user?id=u1", "old-token|/auth/user?id=u1"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("peer saw %v, want %v", got, want)
	}
	if _, err := (*peerClient)(nil).Do(httptest.NewRequest("GET", "/x", nil)); err == nil {
		t.Fatal("an unconfigured peer must be an error")
	}
}
