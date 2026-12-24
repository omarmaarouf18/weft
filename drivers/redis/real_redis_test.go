package redis_test

// Tests against a real Redis server. They run when TEST_REDIS_URI points at
// one (CI starts a Redis service container) and are skipped otherwise, so a
// local `go test` stays fast on miniredis. Every test FLUSHes the database
// named in the URI: point it at a throwaway server or database.
//
// They cover what miniredis does not model faithfully: the conformance
// suites on the real server, stream semantics (approximate trimming,
// XAUTOCLAIM of deleted entries, a stream deleted under a blocked reader),
// blocking reads longer than the client read timeout, a stalled server, and
// connections the server drops (CLIENT KILL), which miniredis does not
// support at all.

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	weftredis "github.com/omarmaarouf18/weft/drivers/redis"
	"github.com/omarmaarouf18/weft/kit/bus"
	"github.com/omarmaarouf18/weft/kit/bus/bustest"
	"github.com/omarmaarouf18/weft/kit/kv/kvtest"
	"github.com/omarmaarouf18/weft/kit/pubsub"
	"github.com/omarmaarouf18/weft/kit/pubsub/pubsubtest"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/kit/ratelimit/ratelimittest"
	goredis "github.com/redis/go-redis/v9"
)

// realOptions returns the client options for TEST_REDIS_URI, or skips.
func realOptions(t *testing.T) *goredis.Options {
	t.Helper()
	uri := os.Getenv("TEST_REDIS_URI")
	if uri == "" {
		t.Skip("TEST_REDIS_URI not set (CI runs this against a real Redis)")
	}
	o, err := goredis.ParseURL(uri)
	if err != nil {
		t.Fatalf("TEST_REDIS_URI: %v", err)
	}
	return o
}

// realClient opens a client to the test database; tweak adjusts the
// options before the client is built.
func realClient(t *testing.T, tweak func(*goredis.Options)) *goredis.Client {
	t.Helper()
	o := realOptions(t)
	if tweak != nil {
		tweak(o)
	}
	c := goredis.NewClient(o)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// realRedis opens a client to an empty test database.
func realRedis(t *testing.T) *goredis.Client {
	t.Helper()
	c := realClient(t, nil)
	if err := c.FlushDB(context.Background()).Err(); err != nil {
		t.Fatalf("flush test database: %v", err)
	}
	return c
}

// advanceTTLs is the real server's fast-forward: it shortens every key's
// remaining lifetime by d and deletes the keys that would have expired.
// The KV and rate limit stores keep all their timing in key TTLs, so this
// is the same as waiting d.
func advanceTTLs(t *testing.T, rdb *goredis.Client) func(time.Duration) {
	return func(d time.Duration) {
		ctx := context.Background()
		it := rdb.Scan(ctx, 0, "*", 100).Iterator()
		for it.Next(ctx) {
			k := it.Val()
			ttl, err := rdb.PTTL(ctx, k).Result()
			if err != nil {
				t.Fatalf("PTTL %s: %v", k, err)
			}
			switch {
			case ttl < 0: // no expiry (-1) or already gone (-2)
			case ttl <= d:
				err = rdb.Del(ctx, k).Err()
			default:
				err = rdb.PExpire(ctx, k, ttl-d).Err()
			}
			if err != nil {
				t.Fatalf("advance %s: %v", k, err)
			}
		}
		if err := it.Err(); err != nil {
			t.Fatalf("scan: %v", err)
		}
	}
}

// eventually polls cond every 10 ms until it holds or d passes.
func eventually(d time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return cond()
}

// killClients drops every server connection of the given type
// ("normal" or "pubsub") except the admin's own.
func killClients(t *testing.T, admin *goredis.Client, typ string) {
	t.Helper()
	n, err := admin.ClientKillByFilter(context.Background(), "TYPE", typ, "SKIPME", "yes").Result()
	if err != nil {
		t.Fatalf("CLIENT KILL TYPE %s: %v", typ, err)
	}
	if n == 0 {
		t.Fatalf("CLIENT KILL TYPE %s killed no connection", typ)
	}
}

// logBuffer collects a Bus's log lines.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (l *logBuffer) logger() *slog.Logger { return slog.New(slog.NewTextHandler(l, nil)) }

// --- Conformance on the real server -------------------------------------

func TestRealBusConformance(t *testing.T) {
	bustest.Run(t, func(t *testing.T) (bus.Bus, bus.Bus) {
		realRedis(t)
		return weftredis.NewBus(realClient(t, nil), weftredis.BusOptions{}), weftredis.NewBus(realClient(t, nil), weftredis.BusOptions{})
	})
}

func TestRealBusDrainConformance(t *testing.T) {
	bustest.RunDrain(t, func(t *testing.T) (bus.Bus, bus.Bus) {
		realRedis(t)
		return weftredis.NewBus(realClient(t, nil), weftredis.BusOptions{}), weftredis.NewBus(realClient(t, nil), weftredis.BusOptions{})
	})
}

func TestRealKVConformance(t *testing.T) {
	kvtest.Run(t, func(t *testing.T) kvtest.Harness {
		rdb := realRedis(t)
		return kvtest.Harness{Store: weftredis.NewKV(rdb, "test:"), Advance: advanceTTLs(t, rdb)}
	})
}

func TestRealPubSubConformance(t *testing.T) {
	pubsubtest.Run(t, func(t *testing.T) (pubsub.PubSub, pubsub.PubSub) {
		realRedis(t)
		return weftredis.NewPubSub(realClient(t, nil)), weftredis.NewPubSub(realClient(t, nil))
	})
}

func TestRealLimitsConformance(t *testing.T) {
	ratelimittest.Run(t, func(t *testing.T) ratelimittest.Harness {
		rdb := realRedis(t)
		return ratelimittest.Harness{Store: weftredis.NewLimits(rdb), Advance: advanceTTLs(t, rdb)}
	})
}

// --- Streams --------------------------------------------------------------

// MAXLEN ~ really trims on the server: a stream capped at 10 does not keep
// thousands of entries (Redis trims whole nodes, so a few more than 10 may
// stay).
func TestRealStreamIsTrimmed(t *testing.T) {
	rdb := realRedis(t)
	b := weftredis.NewBus(rdb, weftredis.BusOptions{MaxLen: 10})
	defer b.Close()
	ctx := context.Background()
	for i := 0; i < 2000; i++ {
		if _, err := b.Publish(ctx, "trim", []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	n, err := rdb.XLen(ctx, "bus:trim").Result()
	if err != nil {
		t.Fatal(err)
	}
	if n < 10 || n >= 2000 {
		t.Fatalf("XLEN = %d, want at least 10 and far fewer than 2000", n)
	}
}

// An abandoned message whose entry was deleted (XDEL, or trimmed away)
// before anyone claimed it: Redis 7's XAUTOCLAIM drops it from the pending
// list instead of returning it, so the handler never sees an empty message
// and the pending list drains.
func TestRealClaimSkipsDeletedEntries(t *testing.T) {
	rdb := realRedis(t)
	ctx := context.Background()
	b := weftredis.NewBus(rdb, weftredis.BusOptions{})
	defer b.Close()
	if err := rdb.XGroupCreateMkStream(ctx, "bus:t", "g", "$").Err(); err != nil {
		t.Fatal(err)
	}
	id, err := b.Publish(ctx, "t", []byte("gone"))
	if err != nil {
		t.Fatal(err)
	}
	if err := rdb.XReadGroup(ctx, &goredis.XReadGroupArgs{Group: "g", Consumer: "dead", Streams: []string{"bus:t", ">"}, Count: 1}).Err(); err != nil {
		t.Fatal(err)
	}
	if err := rdb.XDel(ctx, "bus:t", id).Err(); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var got []string
	if err := b.Subscribe(ctx, "t", "g", func(_ context.Context, m bus.Message) error {
		mu.Lock()
		got = append(got, string(m.Data))
		mu.Unlock()
		return nil
	}, bus.ClaimIdle(50*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Publish(ctx, "t", []byte("live")); err != nil {
		t.Fatal(err)
	}
	drained := eventually(5*time.Second, func() bool {
		p, err := rdb.XPending(ctx, "bus:t", "g").Result()
		mu.Lock()
		n := len(got)
		mu.Unlock()
		return err == nil && p.Count == 0 && n >= 1
	})
	time.Sleep(200 * time.Millisecond) // a few more claim rounds
	mu.Lock()
	defer mu.Unlock()
	if !drained || len(got) != 1 || got[0] != "live" {
		t.Fatalf("drained %v, delivered %q; want only \"live\" and an empty pending list", drained, got)
	}
}

// The stream is deleted while a subscriber is blocked on it (FLUSHALL, an
// operator's DEL): the subscriber recreates its group and receives what is
// published afterwards.
func TestRealSubscriberSurvivesStreamDeletion(t *testing.T) {
	rdb := realRedis(t)
	ctx := context.Background()
	b := weftredis.NewBus(rdb, weftredis.BusOptions{Logger: slog.New(slog.DiscardHandler)})
	defer b.Close()
	var got atomic.Value
	if err := b.Subscribe(ctx, "t", "g", func(_ context.Context, m bus.Message) error {
		got.Store(string(m.Data))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // let the reader block
	if err := rdb.Del(ctx, "bus:t").Err(); err != nil {
		t.Fatal(err)
	}
	// Publish until a message lands after the group is back: messages
	// published before that are, correctly, not in the new group.
	ok := eventually(10*time.Second, func() bool {
		if got.Load() != nil {
			return true
		}
		if _, err := b.Publish(ctx, "t", []byte("after")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		return got.Load() != nil
	})
	if !ok {
		t.Fatal("no delivery after the stream was deleted")
	}
}

// --- Timeouts -------------------------------------------------------------

// The bus blocks on XREADGROUP for 2 s by default, longer than this
// client's read timeout. go-redis must extend the read deadline for the
// blocking call: the reader neither logs read failures nor misses a
// message published after a long idle period.
func TestRealBlockingReadOutlastsReadTimeout(t *testing.T) {
	realRedis(t)
	rdb := realClient(t, func(o *goredis.Options) { o.ReadTimeout = 300 * time.Millisecond })
	var logs logBuffer
	b := weftredis.NewBus(rdb, weftredis.BusOptions{Logger: logs.logger()})
	defer b.Close()
	ctx := context.Background()
	got := make(chan string, 1)
	if err := b.Subscribe(ctx, "t", "g", func(_ context.Context, m bus.Message) error {
		got <- string(m.Data)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2500 * time.Millisecond) // one full block, past the read timeout
	if _, err := b.Publish(ctx, "t", []byte("late")); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-got:
		if m != "late" {
			t.Fatalf("got %q", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("message published after an idle block was not delivered")
	}
	if s := logs.String(); strings.Contains(s, "read failed") {
		t.Fatalf("blocking read hit the client read timeout:\n%s", s)
	}
}

// A server that stops answering (CLIENT PAUSE) makes a rate limit check
// fail with an error after the client's read timeout, so the caller can
// fail closed, instead of hanging or allowing the request.
func TestRealStalledServerFailsLimitsWithError(t *testing.T) {
	admin := realRedis(t)
	rdb := realClient(t, func(o *goredis.Options) {
		o.ReadTimeout = 200 * time.Millisecond
		o.MaxRetries = -1 // one attempt, so the bound below is the read timeout
	})
	l := weftredis.NewLimits(rdb)
	ctx := context.Background()
	p := ratelimit.Policy{Limit: 3, Window: time.Minute, Lockout: 30 * time.Second, MaxLockout: 5 * time.Minute}
	if _, err := l.Allow(ctx, "warm", p); err != nil { // open the connection first
		t.Fatal(err)
	}
	if err := admin.Do(ctx, "CLIENT", "PAUSE", 1500, "ALL").Err(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := l.Allow(ctx, "k", p)
	took := time.Since(start)
	time.Sleep(1500*time.Millisecond - took) // let the pause end before cleanup
	if err == nil {
		t.Fatal("Allow on a paused server returned no error")
	}
	if took > time.Second {
		t.Fatalf("Allow took %v on a paused server, want about the 200ms read timeout", took)
	}
}

// --- Reconnects -----------------------------------------------------------

// The server drops every connection: the next commands on the pool
// reconnect instead of surfacing the dead connection to the caller.
func TestRealKVReconnectsAfterDisconnect(t *testing.T) {
	admin := realRedis(t)
	rdb := realClient(t, nil)
	s := weftredis.NewKV(rdb, "test:")
	ctx := context.Background()
	if err := s.Set(ctx, "k", []byte("v"), 0); err != nil {
		t.Fatal(err)
	}
	killClients(t, admin, "normal")
	v, ok, err := s.Get(ctx, "k")
	if err != nil || !ok || string(v) != "v" {
		t.Fatalf("Get after disconnect = %q %v %v", v, ok, err)
	}
}

// A subscriber whose connection the server drops reconnects and keeps
// receiving: its read loop is not stuck on the dead connection.
func TestRealBusSubscriberReconnects(t *testing.T) {
	admin := realRedis(t)
	ctx := context.Background()
	sub := weftredis.NewBus(realClient(t, nil), weftredis.BusOptions{Logger: slog.New(slog.DiscardHandler)})
	defer sub.Close()
	pub := weftredis.NewBus(realClient(t, nil), weftredis.BusOptions{})
	defer pub.Close()
	got := make(chan string, 4)
	if err := sub.Subscribe(ctx, "t", "g", func(_ context.Context, m bus.Message) error {
		got <- string(m.Data)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // let the reader block
	killClients(t, admin, "normal")
	if _, err := pub.Publish(ctx, "t", []byte("after")); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-got:
		if m != "after" {
			t.Fatalf("got %q", m)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no delivery after the subscriber's connection was killed")
	}
}

// A Pub/Sub subscription whose connection the server drops resubscribes:
// messages published once it is back are delivered. (Messages published
// while it was gone are lost: Pub/Sub is at-most-once.)
func TestRealPubSubResubscribesAfterDisconnect(t *testing.T) {
	admin := realRedis(t)
	ctx := context.Background()
	ps := weftredis.NewPubSub(realClient(t, nil))
	var exact, prefix atomic.Int32
	sub, err := ps.Subscribe(ctx, func(ch string, _ []byte) {
		if ch == "room" {
			exact.Add(1)
		} else {
			prefix.Add(1)
		}
	}, "room", "ws:*")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	killClients(t, admin, "pubsub")
	ok := eventually(10*time.Second, func() bool {
		_ = ps.Publish(ctx, "room", []byte("x"))
		_ = ps.Publish(ctx, "ws:u1", []byte("x"))
		time.Sleep(50 * time.Millisecond)
		return exact.Load() > 0 && prefix.Load() > 0
	})
	if !ok {
		t.Fatalf("after disconnect: %d exact, %d pattern deliveries", exact.Load(), prefix.Load())
	}
}

// The server forgets its scripts (SCRIPT FLUSH, a restart, a failover to a
// replica that never loaded them): the rate limiter falls back from
// EVALSHA to EVAL instead of failing with NOSCRIPT.
func TestRealLimitsSurviveScriptFlush(t *testing.T) {
	rdb := realRedis(t)
	l := weftredis.NewLimits(rdb)
	ctx := context.Background()
	p := ratelimit.Policy{Limit: 1, Window: time.Minute, Lockout: 30 * time.Second, MaxLockout: 5 * time.Minute}
	if r, err := l.Allow(ctx, "k", p); err != nil || r.Locked {
		t.Fatalf("first Allow = %+v, %v", r, err)
	}
	if err := rdb.ScriptFlush(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	r, err := l.Allow(ctx, "k", p)
	if err != nil || !r.Locked {
		t.Fatalf("Allow after SCRIPT FLUSH = %+v, %v; want locked, no error", r, err)
	}
}

// A flushed database must not make signed-out users signed in again (#46).
func TestRealRevocationSurvivesFlush(t *testing.T) {
	rdb := realRedis(t)
	checkRevocationSurvivesFlush(t, rdb, func() {
		if err := rdb.FlushDB(context.Background()).Err(); err != nil {
			t.Fatalf("flush: %v", err)
		}
	})
}
