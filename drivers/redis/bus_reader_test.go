package redis_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	weftredis "github.com/omarmaarouf18/weft/drivers/redis"
	"github.com/omarmaarouf18/weft/kit/bus"
	goredis "github.com/redis/go-redis/v9"
)

// A service with as many subscriptions as its pool has connections used to
// wait for a blocked read to end (2 s) on every other Redis call.
func TestSubscriptionsDoNotHoldPoolConnections(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := goredis.NewClient(&goredis.Options{Addr: mr.Addr(), PoolSize: 2})
	t.Cleanup(func() { _ = rdb.Close() })
	b := weftredis.NewBus(rdb, weftredis.BusOptions{})
	got := make(chan string, 4)
	for i := range 4 {
		topic := fmt.Sprintf("topic.%d", i)
		if err := b.Subscribe(t.Context(), topic, "g", func(_ context.Context, m bus.Message) error { got <- m.Topic; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(200 * time.Millisecond) // every subscription is in its blocking read

	for range 5 {
		start := time.Now()
		if err := rdb.Get(t.Context(), "k").Err(); err != goredis.Nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d > 500*time.Millisecond {
			t.Fatalf("a GET waited %s behind the subscriptions", d)
		}
	}

	seen := map[string]bool{}
	for i := range 4 {
		if _, err := b.Publish(t.Context(), fmt.Sprintf("topic.%d", i), []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	for range 4 {
		select {
		case topic := <-got:
			seen[topic] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("delivered on %v only", seen)
		}
	}

	// Close ends the reading connections too; the caller's client stays open.
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rdb.Ping(t.Context()).Err(); err != nil {
		t.Fatalf("Close must leave the caller's client usable: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for mr.CurrentConnectionCount() > 2 {
		if time.Now().After(deadline) {
			t.Fatalf("%d connections left after Close, want at most the pool's 2", mr.CurrentConnectionCount())
		}
		time.Sleep(10 * time.Millisecond)
	}
}
