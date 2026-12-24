package redis_test

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	weftredis "github.com/omarmaarouf18/weft/drivers/redis"
	"github.com/omarmaarouf18/weft/kit/bus"
	goredis "github.com/redis/go-redis/v9"
)

// fakeSentinel answers what go-redis asks a Sentinel: where the master is.
func fakeSentinel(t *testing.T, mr *miniredis.Miniredis) string {
	t.Helper()
	s, err := server.NewServer("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	_ = s.Register("SENTINEL", func(c *server.Peer, _ string, args []string) {
		if strings.EqualFold(args[0], "get-master-addr-by-name") {
			c.WriteStrings([]string{mr.Host(), mr.Port()})
			return
		}
		c.WriteLen(0) // no other Sentinels, no replicas
	})
	_ = s.Register("PING", func(c *server.Peer, _ string, _ []string) { c.WriteInline("PONG") })
	_ = s.Register("SUBSCRIBE", func(c *server.Peer, cmd string, args []string) {
		for i, ch := range args {
			c.WritePushLen(3)
			c.WriteBulk(strings.ToLower(cmd))
			c.WriteBulk(ch)
			c.WriteInt(i + 1)
		}
	})
	return s.Addr().String()
}

// With Sentinel the subscriptions read through a client that follows
// failovers, and still leave the shared pool alone.
func TestSentinelSubscriptionsDoNotHoldPoolConnections(t *testing.T) {
	mr := miniredis.RunT(t)
	d := weftredis.New(weftredis.Required())
	s, err := newService(t, map[string]string{"REDIS_SENTINEL_ADDRS": fakeSentinel(t, mr)}, d)
	if err != nil {
		t.Fatal(err)
	}
	n := 10*runtime.GOMAXPROCS(0) + 2 // more than the default pool
	got := make(chan struct{}, n)
	for i := range n {
		if err := s.Bus.Subscribe(t.Context(), fmt.Sprintf("topic.%d", i), "g", func(context.Context, bus.Message) error { got <- struct{}{}; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(300 * time.Millisecond) // every subscription is in its blocking read
	start := time.Now()
	if err := d.Client().Get(t.Context(), "k").Err(); err != goredis.Nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Fatalf("a GET waited %s behind the subscriptions", took)
	}
	if _, err := s.Bus.Publish(t.Context(), fmt.Sprintf("topic.%d", n-1), nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("the last subscription received nothing")
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for mr.CurrentConnectionCount() > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d connections left after shutdown", mr.CurrentConnectionCount())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A bus built over somebody else's Sentinel client must not read through a
// copy of it: the copy would miss failovers. This also notices a go-redis
// that names such clients differently.
func TestForeignSentinelClientReadsThroughItsOwnPool(t *testing.T) {
	rdb := goredis.NewFailoverClient(&goredis.FailoverOptions{MasterName: "m", SentinelAddrs: []string{"127.0.0.1:1"}})
	defer func() { _ = rdb.Close() }()
	if !weftredis.ReadsThrough(weftredis.NewBus(rdb, weftredis.BusOptions{}), rdb) {
		t.Fatal("blocking reads use a client that does not follow Sentinel")
	}
	plain := goredis.NewClient(&goredis.Options{Addr: "127.0.0.1:1"})
	defer func() { _ = plain.Close() }()
	if weftredis.ReadsThrough(weftredis.NewBus(plain, weftredis.BusOptions{}), plain) {
		t.Fatal("blocking reads use the shared pool")
	}
}
