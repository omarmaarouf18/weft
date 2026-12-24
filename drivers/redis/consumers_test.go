package redis_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	weftredis "github.com/omarmaarouf18/weft/drivers/redis"
	"github.com/omarmaarouf18/weft/kit/bus"
	goredis "github.com/redis/go-redis/v9"
)

func consumers(t *testing.T, rdb *goredis.Client) []string {
	t.Helper()
	cs, err := rdb.XInfoConsumers(context.Background(), "bus:t", "g").Result()
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(cs))
	for i, c := range cs {
		names[i] = c.Name
	}
	return names
}

// Clean restarts leave no consumer behind.
func TestCloseRemovesConsumer(t *testing.T) {
	onBoth(t, func(t *testing.T, rdb *goredis.Client) {
		ctx := context.Background()
		for i := 0; i < 2; i++ {
			b := weftredis.NewBus(rdb, weftredis.BusOptions{})
			got := make(chan struct{}, 1)
			if err := b.Subscribe(ctx, "t", "g", func(context.Context, bus.Message) error { got <- struct{}{}; return nil }); err != nil {
				t.Fatal(err)
			}
			if _, err := b.Publish(ctx, "t", []byte("x")); err != nil {
				t.Fatal(err)
			}
			<-got
			if n := len(consumers(t, rdb)); n != 1 {
				t.Fatalf("%d consumers while one instance runs, want 1", n)
			}
			if err := b.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if cs := consumers(t, rdb); len(cs) != 0 {
			t.Fatalf("consumers after clean restarts = %q, want none", cs)
		}
	})
}

// Removing the consumer must not remove its pending messages: a message that
// failed just before the instance stopped is still retried by another one.
func TestCloseKeepsPendingMessages(t *testing.T) {
	onBoth(t, func(t *testing.T, rdb *goredis.Client) {
		ctx := context.Background()
		a := weftredis.NewBus(rdb, weftredis.BusOptions{Logger: slog.New(slog.DiscardHandler)})
		failed := make(chan struct{})
		if err := a.Subscribe(ctx, "t", "g", func(context.Context, bus.Message) error {
			close(failed)
			return errors.New("transient")
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Publish(ctx, "t", []byte("x")); err != nil {
			t.Fatal(err)
		}
		<-failed
		if err := a.Close(); err != nil {
			t.Fatal(err)
		}
		if n := pending(t, rdb); n != 1 {
			t.Fatalf("pending after Close = %d, want the failed message", n)
		}
		b := weftredis.NewBus(rdb, weftredis.BusOptions{})
		defer b.Close()
		got := make(chan struct{}, 1)
		if err := b.Subscribe(ctx, "t", "g", func(context.Context, bus.Message) error { got <- struct{}{}; return nil }, bus.ClaimIdle(50*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		select {
		case <-got:
		case <-time.After(5 * time.Second):
			t.Fatal("the message of the stopped instance was lost")
		}
	})
}

// A running instance removes the consumers crashed ones left, one with
// pending messages only after those were claimed.
// (miniredis does not track a consumer's idle time, so this needs real Redis.)
func TestRealStaleConsumersAreRemoved(t *testing.T) {
	rdb := realRedis(t)
	ctx := context.Background()
	if err := rdb.XGroupCreateMkStream(ctx, "bus:t", "g", "$").Err(); err != nil {
		t.Fatal(err)
	}
	if err := rdb.XGroupCreateConsumer(ctx, "bus:t", "g", "empty").Err(); err != nil {
		t.Fatal(err)
	}
	if err := rdb.XAdd(ctx, &goredis.XAddArgs{Stream: "bus:t", Values: map[string]any{"d": "x"}}).Err(); err != nil {
		t.Fatal(err)
	}
	if err := rdb.XReadGroup(ctx, &goredis.XReadGroupArgs{Group: "g", Consumer: "crashed", Streams: []string{"bus:t", ">"}}).Err(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)

	// Only the sweep at the start runs, and nothing is claimed yet.
	first := weftredis.NewBus(rdb, weftredis.BusOptions{})
	defer first.Close()
	weftredis.SweepConsumers(first, 50*time.Millisecond, time.Hour)
	if err := first.Subscribe(ctx, "t", "g", func(context.Context, bus.Message) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if !eventually(5*time.Second, func() bool { return !slices.Contains(consumers(t, rdb), "empty") }) {
		t.Fatalf("consumers = %q, want the empty one removed", consumers(t, rdb))
	}
	if !slices.Contains(consumers(t, rdb), "crashed") || pending(t, rdb) != 1 {
		t.Fatalf("consumers = %q, %d pending: a consumer with a pending message was removed", consumers(t, rdb), pending(t, rdb))
	}

	// This one claims the message, and a later sweep removes its owner.
	second := weftredis.NewBus(rdb, weftredis.BusOptions{})
	defer second.Close()
	weftredis.SweepConsumers(second, 50*time.Millisecond, 100*time.Millisecond)
	got := make(chan string, 10)
	h := func(_ context.Context, m bus.Message) error { got <- string(m.Data); return nil }
	if err := second.Subscribe(ctx, "t", "g", h, bus.ClaimIdle(50*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if !eventually(5*time.Second, func() bool { return !slices.Contains(consumers(t, rdb), "crashed") }) {
		t.Fatalf("consumers = %q, want the crashed one removed", consumers(t, rdb))
	}
	if d := <-got; d != "x" {
		t.Fatalf("claimed %q", d)
	}

	// With this short limit the sweeps also hit the live consumers while
	// their reads block. They keep receiving, and lose nothing.
	_ = first.Close()
	for i := 0; i < 20; i++ {
		if _, err := second.Publish(ctx, "t", []byte("live")); err != nil {
			t.Fatal(err)
		}
		select {
		case <-got:
		case <-time.After(5 * time.Second):
			t.Fatalf("message %d never arrived after the live consumer was removed", i)
		}
		time.Sleep(60 * time.Millisecond)
	}
}
