package redis_test

// Outage tests: what the services built on this driver do while Redis is
// unreachable, and whether they recover when it is back without a restart.
// They prove the Redis rows of the fail-closed table in docs/SECURITY.md:
//
//	token revocation       store unreachable -> request rejected (503)
//	rate limits, lockouts  store unreachable -> denied (429 at the gateway)
//	readiness              /readyz goes red, /healthz stays green
//
// plus the Pub/Sub and Streams behaviour the docs promise: revocation
// announcements resubscribe, and a consumer resumes without losing a message.
//
// Each test runs against miniredis (always) and against a real server when
// TEST_REDIS_URI is set (CI; the database is flushed). Clients reach the
// server through a faultProxy, which stands in for the server process being
// killed and started again; see faultproxy_test.go.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	weftredis "github.com/omarmaarouf18/weft/drivers/redis"
	"github.com/omarmaarouf18/weft/kit/auth"
	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/bus"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	goredis "github.com/redis/go-redis/v9"
)

// outageEnv is one Redis server and the means to cut clients off from it.
type outageEnv struct {
	direct *goredis.Client // straight to the server, never cut off
	proxy  *faultProxy
	opts   goredis.Options
}

// via returns a client that reaches the server through the proxy, with the
// client's default retry and timeout behaviour.
func (e *outageEnv) via(t *testing.T) *goredis.Client {
	t.Helper()
	o := e.opts
	o.Addr = e.proxy.Addr()
	c := goredis.NewClient(&o)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// uri is a redis:// URI for the proxy, for the driver's own configuration.
func (e *outageEnv) uri() string {
	return fmt.Sprintf("redis://%s/%d", e.proxy.Addr(), e.opts.DB)
}

// runOutage runs fn on miniredis and, when TEST_REDIS_URI is set, on the
// real server.
func runOutage(t *testing.T, fn func(t *testing.T, e *outageEnv)) {
	t.Helper()
	t.Run("miniredis", func(t *testing.T) {
		mr := miniredis.RunT(t)
		fn(t, newOutageEnv(t, &goredis.Options{Addr: mr.Addr()}))
	})
	t.Run("real", func(t *testing.T) {
		if os.Getenv("TEST_REDIS_URI") == "" {
			t.Skip("TEST_REDIS_URI not set (CI runs this against a real Redis)")
		}
		realRedis(t) // empties the test database
		fn(t, newOutageEnv(t, realOptions(t)))
	})
}

func newOutageEnv(t *testing.T, o *goredis.Options) *outageEnv {
	t.Helper()
	direct := goredis.NewClient(o)
	t.Cleanup(func() { _ = direct.Close() })
	return &outageEnv{direct: direct, proxy: newFaultProxy(t, o.Addr), opts: *o}
}

// within fails the test when fn takes longer than d: a fail-closed check
// must answer, not hang.
func within(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	start := time.Now()
	fn()
	if took := time.Since(start); took > d {
		t.Fatalf("%s took %v during the outage, want at most %v", what, took, d)
	}
}

// --- Token revocation --------------------------------------------------------

func TestOutageRevocationFailsClosedAndRecovers(t *testing.T) {
	runOutage(t, func(t *testing.T, e *outageEnv) {
		ctx := context.Background()
		keys, err := newKeys()
		if err != nil {
			t.Fatal(err)
		}
		m, err := jwt.New(jwt.Options{Keys: keys, Store: weftredis.NewKV(e.via(t), ""), Logger: slog.New(slog.DiscardHandler)})
		if err != nil {
			t.Fatal(err)
		}
		var reached atomic.Int32
		h := auth.RequireUser(m, auth.UserOptions{})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			reached.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		call := func(tok string) int {
			req := httptest.NewRequest("GET", "/me", nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			return rec.Code
		}

		good, err := m.Issue(jwt.Subject{UserID: "u1", SID: "s-good"})
		if err != nil {
			t.Fatal(err)
		}
		revoked, err := m.Issue(jwt.Subject{UserID: "u2", SID: "s-revoked"})
		if err != nil {
			t.Fatal(err)
		}
		if err := m.RevokeToken(ctx, revoked); err != nil {
			t.Fatal(err)
		}
		if got := call(good); got != 200 {
			t.Fatalf("valid token with Redis up: %d, want 200", got)
		}
		if got := call(revoked); got != 401 {
			t.Fatalf("revoked token with Redis up: %d, want 401", got)
		}

		// Redis dies. A valid token must not be admitted on the strength of
		// "no revocation marker found": the lookup could not run at all.
		e.proxy.Kill()
		before := reached.Load()
		for name, tok := range map[string]string{"valid token": good, "revoked token": revoked} {
			within(t, 6*time.Second, name, func() {
				if got := call(tok); got != http.StatusServiceUnavailable {
					t.Fatalf("%s with Redis down: %d, want 503", name, got)
				}
			})
		}
		if reached.Load() != before {
			t.Fatal("a handler ran while the revocation store was unreachable")
		}
		// Revoking is refused loudly too: the caller must know it did not take.
		if err := m.RevokeSession(ctx, "s-good"); err == nil {
			t.Fatal("RevokeSession reported success while Redis was down")
		}
		if err := m.RevokeToken(ctx, good); err == nil {
			t.Fatal("RevokeToken reported success while Redis was down")
		}
		if err := m.RevokeAllUserTokens(ctx, "u1"); err == nil {
			t.Fatal("RevokeAllUserTokens reported success while Redis was down")
		}

		// Redis returns: the same manager and client recover on their own,
		// and what was revoked before the outage is still revoked.
		e.proxy.Start()
		if !eventually(10*time.Second, func() bool { return call(good) == 200 }) {
			t.Fatalf("valid token never recovered after Redis came back (last status %d)", call(good))
		}
		if got := call(revoked); got != 401 {
			t.Fatalf("revoked token after the outage: %d, want 401 (the marker must survive)", got)
		}
		// The revocation that failed during the outage can be retried and holds.
		if err := m.RevokeSession(ctx, "s-good"); err != nil {
			t.Fatalf("RevokeSession after recovery: %v", err)
		}
		if got := call(good); got != 401 {
			t.Fatalf("token of a session revoked after recovery: %d, want 401", got)
		}
	})
}

// --- Rate limits and lockouts --------------------------------------------------

func TestOutageRateLimitsDenyAndRecover(t *testing.T) {
	runOutage(t, func(t *testing.T, e *outageEnv) {
		limits := weftredis.NewLimits(e.via(t))
		rl := ratelimit.NewRateLimiter(limits, 100, time.Minute, "outage:rl")
		lockout := ratelimit.NewAuthRateLimiter(limits, "outage:login")

		if limited, _ := rl.CheckAndRecord("10.0.0.1"); limited {
			t.Fatal("first request limited with Redis up")
		}
		if locked, _ := lockout.IsLocked("alice"); locked {
			t.Fatal("account locked with Redis up and no failures")
		}

		e.proxy.Kill()
		within(t, 8*time.Second, "rate limit check", func() {
			if limited, retry := rl.CheckAndRecord("10.0.0.2"); !limited || retry <= 0 {
				t.Fatalf("rate limit with Redis down: limited=%v retry=%v, want a denial with a retry time", limited, retry)
			}
		})
		within(t, 8*time.Second, "lockout check", func() {
			if locked, retry := lockout.IsLocked("alice"); !locked || retry <= 0 {
				t.Fatalf("lockout check with Redis down: locked=%v retry=%v, want locked", locked, retry)
			}
		})
		if retry := lockout.RecordFailure("alice"); retry <= 0 {
			t.Fatal("a failure recorded with Redis down must lock the account out, not count as free")
		}

		e.proxy.Start()
		if !eventually(10*time.Second, func() bool {
			limited, _ := rl.CheckAndRecord("10.0.0.3")
			return !limited
		}) {
			t.Fatal("rate limit never recovered after Redis came back")
		}
		if locked, _ := lockout.IsLocked("alice"); locked {
			t.Fatal("lockout check still denies after Redis came back (a denial during the outage must not be stored)")
		}
	})
}

// --- Readiness ----------------------------------------------------------------

func TestOutageReadinessGoesRedAndRecovers(t *testing.T) {
	runOutage(t, func(t *testing.T, e *outageEnv) {
		s, err := newService(t, map[string]string{"REDIS_URI": e.uri()}, weftredis.New(weftredis.Required()))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
		h := s.Handler()
		probe := func(path string) (int, map[string]string) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
			var body struct{ Checks map[string]string }
			_ = json.NewDecoder(rec.Body).Decode(&body)
			return rec.Code, body.Checks
		}

		if code, checks := probe("/readyz"); code != 200 || checks["redis"] != "ok" {
			t.Fatalf("readyz with Redis up: %d %v", code, checks)
		}

		e.proxy.Kill()
		within(t, 5*time.Second, "readiness probe", func() {
			code, checks := probe("/readyz")
			if code != http.StatusServiceUnavailable || checks["redis"] == "ok" || checks["redis"] == "" {
				t.Fatalf("readyz with Redis down: %d %v, want 503 and a failed redis check", code, checks)
			}
		})
		// Liveness is about the process: a Redis outage must not make the
		// orchestrator restart every instance.
		if code, _ := probe("/healthz"); code != 200 {
			t.Fatalf("healthz with Redis down: %d, want 200", code)
		}

		e.proxy.Start()
		var code int
		var checks map[string]string
		if !eventually(10*time.Second, func() bool {
			code, checks = probe("/readyz")
			return code == 200
		}) {
			t.Fatalf("readyz never recovered after Redis came back: %d %v", code, checks)
		}
		if checks["redis"] != "ok" {
			t.Fatalf("readyz checks after recovery: %v", checks)
		}
	})
}

// --- Streams: consumers resume, nothing is lost ---------------------------------

// A consumer cut off from Redis keeps its place: messages published while it
// was gone (by other instances), messages it was handling when the server
// died, and messages published afterwards are all delivered once it is back.
// Delivery is at least once, so the assertion is "seen", never "seen once".
func TestOutageBusConsumerResumesWithoutLoss(t *testing.T) {
	runOutage(t, func(t *testing.T, e *outageEnv) {
		ctx := context.Background()
		quiet := weftredis.BusOptions{Logger: slog.New(slog.DiscardHandler)}
		consumer := weftredis.NewBus(e.via(t), quiet)
		defer consumer.Close()
		other := weftredis.NewBus(e.direct, quiet) // another instance, not affected
		defer other.Close()
		mine := weftredis.NewBus(e.via(t), quiet) // this instance's publisher

		var mu sync.Mutex
		seen := map[string]int{}
		inflight, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		if err := consumer.Subscribe(ctx, "outage.t", "g", func(_ context.Context, m bus.Message) error {
			if string(m.Data) == "inflight" {
				once.Do(func() { close(inflight) })
				<-release
			}
			mu.Lock()
			seen[string(m.Data)]++
			mu.Unlock()
			return nil
		}, bus.ClaimIdle(200*time.Millisecond), bus.Concurrency(4)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond) // let the reader block
		got := func(ids ...string) bool {
			mu.Lock()
			defer mu.Unlock()
			for _, id := range ids {
				if seen[id] == 0 {
					return false
				}
			}
			return true
		}
		publish := func(b bus.Bus, ids ...string) {
			t.Helper()
			for _, id := range ids {
				if _, err := b.Publish(ctx, "outage.t", []byte(id)); err != nil {
					t.Fatalf("publish %s: %v", id, err)
				}
			}
		}

		publish(other, "before-1", "before-2")
		if !eventually(10*time.Second, func() bool { return got("before-1", "before-2") }) {
			t.Fatal("consumer did not receive messages with Redis up")
		}
		publish(other, "inflight")
		select {
		case <-inflight:
		case <-time.After(10 * time.Second):
			t.Fatal("handler never started")
		}

		e.proxy.Kill()
		// This instance cannot publish: the caller is told, nothing is dropped silently.
		if _, err := mine.Publish(ctx, "outage.t", []byte("after-retry")); err == nil {
			t.Fatal("Publish reported success with Redis unreachable")
		}
		publish(other, "during-1", "during-2") // other instances keep publishing
		close(release)                         // the handler returns; its acknowledgement cannot reach Redis
		time.Sleep(300 * time.Millisecond)

		e.proxy.Start()
		all := []string{"before-1", "before-2", "inflight", "during-1", "during-2"}
		if !eventually(30*time.Second, func() bool { return got(all...) }) {
			mu.Lock()
			defer mu.Unlock()
			t.Fatalf("after Redis came back the consumer has seen %v, want every one of %v", seen, all)
		}
		// The failed publish succeeds on retry, and the same consumer gets it.
		if !eventually(10*time.Second, func() bool {
			_, err := mine.Publish(ctx, "outage.t", []byte("after-retry"))
			return err == nil
		}) {
			t.Fatal("Publish never recovered after Redis came back")
		}
		if !eventually(10*time.Second, func() bool { return got("after-retry") }) {
			t.Fatal("consumer did not receive the message published after the outage")
		}
	})
}

// --- Pub/Sub: revocation announcements ------------------------------------------

// The announcement channel (account:events, which closes WebSockets of a
// revoked session) resubscribes after Redis returns. Announcements made
// during the outage are lost by design (Pub/Sub is at most once); the
// revocation itself is not, because the marker is in the store.
func TestOutagePubSubResubscribes(t *testing.T) {
	runOutage(t, func(t *testing.T, e *outageEnv) {
		ctx := context.Background()
		ps := weftredis.NewPubSub(e.via(t))
		var n atomic.Int32
		sub, err := ps.Subscribe(ctx, func(string, []byte) { n.Add(1) }, "account:events")
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Close()
		pub := weftredis.NewPubSub(e.direct)
		if !eventually(10*time.Second, func() bool {
			_ = pub.Publish(ctx, "account:events", []byte("x"))
			time.Sleep(20 * time.Millisecond)
			return n.Load() > 0
		}) {
			t.Fatal("no delivery with Redis up")
		}

		e.proxy.Kill()
		time.Sleep(500 * time.Millisecond)
		e.proxy.Start()
		n.Store(0)
		if !eventually(15*time.Second, func() bool {
			_ = pub.Publish(ctx, "account:events", []byte("x"))
			time.Sleep(50 * time.Millisecond)
			return n.Load() > 0
		}) {
			t.Fatal("subscription never recovered after Redis came back")
		}
	})
}

// newKeys makes a throwaway Ed25519 key set for a test issuer.
func newKeys() (*jwt.SigningKeys, error) {
	k, err := jwt.GenerateSigningKey("outage-1")
	if err != nil {
		return nil, err
	}
	return jwt.NewSigningKeys(k)
}
