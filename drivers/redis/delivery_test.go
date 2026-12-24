package redis_test

// Who holds a message while it is queued, running, acknowledged or stuck.
// bustest.RunDrain has the rules every bus shares; these are the parts that
// need Redis to look at.

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	weftredis "github.com/omarmaarouf18/weft/drivers/redis"
	"github.com/omarmaarouf18/weft/kit/bus"
	goredis "github.com/redis/go-redis/v9"
)

// onBoth runs f on miniredis and, when TEST_REDIS_URI is set, on real Redis.
func onBoth(t *testing.T, f func(t *testing.T, rdb *goredis.Client)) {
	t.Run("miniredis", func(t *testing.T) { f(t, client(t, miniredis.RunT(t))) })
	t.Run("redis", func(t *testing.T) { f(t, realRedis(t)) })
}

func pending(t *testing.T, rdb *goredis.Client) int64 {
	t.Helper()
	p, err := rdb.XPending(context.Background(), "bus:t", "g").Result()
	if err != nil {
		t.Fatal(err)
	}
	return p.Count
}

// Messages fetched while every handler is busy wait for a free one without
// being delivered again, however long the queue takes.
func TestQueuedMessagesRunOnce(t *testing.T) {
	onBoth(t, func(t *testing.T, rdb *goredis.Client) {
		ctx := context.Background()
		b := weftredis.NewBus(rdb, weftredis.BusOptions{})
		defer b.Close()
		var calls, done atomic.Int32
		if err := b.Subscribe(ctx, "t", "g", func(context.Context, bus.Message) error {
			calls.Add(1)
			time.Sleep(300 * time.Millisecond)
			done.Add(1)
			return nil
		}, bus.Concurrency(3), bus.ClaimIdle(200*time.Millisecond), bus.HandlerTimeout(2*time.Second)); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 12; i++ {
			if _, err := b.Publish(ctx, "t", []byte("x")); err != nil {
				t.Fatal(err)
			}
		}
		if !eventually(10*time.Second, func() bool { return done.Load() >= 12 && pending(t, rdb) == 0 }) {
			t.Fatalf("queue did not drain: %d calls, %d pending", calls.Load(), pending(t, rdb))
		}
		if n := calls.Load(); n != 12 {
			t.Fatalf("handlers ran %d times for 12 successful messages, want 12", n)
		}
	})
}

// A handler that finishes during Close has its message acknowledged, so no
// other instance repeats the work.
func TestCloseAcknowledgesFinishedWork(t *testing.T) {
	onBoth(t, func(t *testing.T, rdb *goredis.Client) {
		ctx := context.Background()
		b := weftredis.NewBus(rdb, weftredis.BusOptions{})
		started := make(chan struct{})
		if err := b.Subscribe(ctx, "t", "g", func(context.Context, bus.Message) error {
			close(started)
			time.Sleep(300 * time.Millisecond)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Publish(ctx, "t", []byte("x")); err != nil {
			t.Fatal(err)
		}
		<-started
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}
		if n := pending(t, rdb); n != 0 {
			t.Fatalf("pending after Close = %d, want 0", n)
		}
	})
}

// A handler that ignores its context and hangs keeps neither its own message
// nor the ones queued behind it: another instance gets them.
func TestHungHandlerLosesItsMessages(t *testing.T) {
	onBoth(t, func(t *testing.T, rdb *goredis.Client) {
		ctx := context.Background()
		opts := []bus.SubscribeOption{bus.ClaimIdle(100 * time.Millisecond), bus.HandlerTimeout(200 * time.Millisecond)}
		hung := weftredis.NewBus(rdb, weftredis.BusOptions{Logger: slog.New(slog.DiscardHandler)})
		release := make(chan struct{})
		defer hung.Close()
		defer close(release)
		if err := hung.Subscribe(ctx, "t", "g", func(context.Context, bus.Message) error { <-release; return nil }, opts...); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			if _, err := hung.Publish(ctx, "t", []byte("x")); err != nil {
				t.Fatal(err)
			}
		}
		if !eventually(5*time.Second, func() bool { return pending(t, rdb) == 2 }) {
			t.Fatal("the first instance never fetched both messages")
		}
		healthy := weftredis.NewBus(rdb, weftredis.BusOptions{})
		defer healthy.Close()
		if err := healthy.Subscribe(ctx, "t", "g", func(context.Context, bus.Message) error { return nil },
			append(opts, bus.MaxDeliveries(1000))...); err != nil {
			t.Fatal(err)
		}
		if !eventually(10*time.Second, func() bool { return pending(t, rdb) == 0 }) {
			t.Fatalf("%d messages still stuck behind a hung handler", pending(t, rdb))
		}
	})
}

// Renewing the claim of a slow handler does not use up delivery attempts.
// (miniredis counts XCLAIM JUSTID as a delivery, so this needs real Redis.)
func TestRealRenewingIsNotAnAttempt(t *testing.T) {
	rdb := realRedis(t)
	ctx := context.Background()
	b := weftredis.NewBus(rdb, weftredis.BusOptions{Logger: slog.New(slog.DiscardHandler)})
	defer b.Close()
	attempts := make(chan int, 10)
	if err := b.Subscribe(ctx, "t", "g", func(_ context.Context, m bus.Message) error {
		attempts <- m.Attempt
		time.Sleep(500 * time.Millisecond) // about seven renewals
		if m.Attempt == 1 {
			return errors.New("transient")
		}
		return nil
	}, bus.ClaimIdle(200*time.Millisecond), bus.HandlerTimeout(5*time.Second), bus.MaxDeliveries(3)); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Publish(ctx, "t", []byte("x")); err != nil {
		t.Fatal(err)
	}
	for want := 1; want <= 2; want++ {
		select {
		case got := <-attempts:
			if got != want {
				t.Fatalf("attempt %d reported as %d", want, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("attempt %d never came", want)
		}
	}
}
