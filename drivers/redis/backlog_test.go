package redis_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	weftredis "github.com/omarmaarouf18/weft/drivers/redis"
	"github.com/omarmaarouf18/weft/kit/bus"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
	goredis "github.com/redis/go-redis/v9"
)

// Backlog reports, per subscribed topic and group, what is delivered and
// unacknowledged (pending), what is not delivered yet (lag), the stream
// length and the dead letters.
func TestBacklog(t *testing.T) {
	mr := miniredis.RunT(t)
	backlogCase(t, client(t, mr), false)
}

// The real server also reports lag (miniredis computes it differently).
func TestRealBacklog(t *testing.T) { backlogCase(t, realRedis(t), true) }

func backlogCase(t *testing.T, rdb *goredis.Client, lag bool) {
	ctx := context.Background()
	b := weftredis.NewBus(rdb, weftredis.BusOptions{})
	defer b.Close()

	release := make(chan struct{})
	started := make(chan struct{}, 10)
	if err := b.Subscribe(ctx, "orders", "billing", func(ctx context.Context, m bus.Message) error {
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		if string(m.Data) == "poison" {
			return bus.Permanent(errors.New("bad payload"))
		}
		return nil
	}, bus.Concurrency(1), bus.HandlerTimeout(time.Minute)); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"poison", "b", "c"} {
		if _, err := b.Publish(ctx, "orders", []byte(d)); err != nil {
			t.Fatal(err)
		}
	}
	<-started // the first message is in the handler

	var bl []weftredis.Backlog
	ok := eventually(5*time.Second, func() bool {
		var err error
		bl, err = b.Backlog(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// The message in the handler is pending; whatever the reader has
		// not fetched yet is lag. Together they are all three.
		return len(bl) == 1 && bl[0].Pending >= 1 && (!lag || bl[0].Pending+bl[0].Lag == 3)
	})
	if !ok {
		t.Fatalf("while the handler blocks: %+v", bl)
	}
	if bl[0].Topic != "orders" || bl[0].Group != "billing" || bl[0].Length != 3 || bl[0].DeadLetters != 0 {
		t.Fatalf("backlog = %+v", bl[0])
	}

	close(release)
	ok = eventually(5*time.Second, func() bool {
		var err error
		bl, err = b.Backlog(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(bl) == 1 && bl[0].Pending == 0 && (!lag || bl[0].Lag == 0) && bl[0].DeadLetters == 1
	})
	if !ok {
		t.Fatalf("after the handler drains: %+v", bl)
	}
}

// A topic nobody subscribed to on this bus is not reported, and a bus with
// no subscriptions reports nothing.
func TestBacklogOnlyCoversSubscriptions(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := client(t, mr)
	b := weftredis.NewBus(rdb, weftredis.BusOptions{})
	defer b.Close()
	ctx := context.Background()
	if _, err := b.Publish(ctx, "other", []byte("x")); err != nil {
		t.Fatal(err)
	}
	bl, err := b.Backlog(ctx)
	if err != nil || len(bl) != 0 {
		t.Fatalf("Backlog = %+v, %v; want nothing", bl, err)
	}
}

// The driver exports the backlog as gauges labelled by service, topic and
// group, and stops reading it on shutdown.
func TestDriverExportsBacklogGauges(t *testing.T) {
	mr := miniredis.RunT(t)
	reg := obs.NewRegistry()
	d := weftredis.New(weftredis.Required(), weftredis.BacklogEvery(20*time.Millisecond))
	s, err := service.New("orders", service.WithGetenv(envOf(map[string]string{
		"APP_ENV": "test", "PORT": "0", "GRPC_PORT": "0", "REDIS_URI": "redis://" + mr.Addr(),
	})), service.WithRegistry(reg), service.With(d))
	if err != nil {
		t.Fatal(err)
	}
	block := make(chan struct{})
	release := sync.OnceFunc(func() { close(block) })
	defer release()
	if err := s.Subscribe("orders.created", func(ctx context.Context, _ bus.Message) error {
		select {
		case <-block:
		case <-ctx.Done():
		}
		return nil
	}, bus.Concurrency(1)); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := s.Publish(context.Background(), "orders.created", map[string]int{"n": i}); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{
		`bus_consumer_pending{service="orders",topic="orders.created",group="orders"} `,
		`bus_consumer_lag{service="orders",topic="orders.created",group="orders"} `,
		`bus_stream_length{service="orders",topic="orders.created"} 3`,
		`bus_dead_letters{service="orders",topic="orders.created"} 0`,
	}
	var text string
	ok := eventually(5*time.Second, func() bool {
		var buf bytes.Buffer
		reg.Render(&buf)
		text = buf.String()
		for _, w := range want {
			if !strings.Contains(text, w) {
				return false
			}
		}
		return true
	})
	if !ok {
		t.Fatalf("metrics lack %q:\n%s", want, text)
	}
	release() // Shutdown waits for running handlers
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

// BusMaxLen reaches the bus: the topic's stream and its dead-letter stream
// are both trimmed to about that length. Approximate trimming needs the
// real server; see TestRealStreamIsTrimmed for the bus on its own.
func TestRealBusMaxLenOption(t *testing.T) {
	rdb := realRedis(t)
	reg := obs.NewRegistry()
	d := weftredis.New(weftredis.WithClient(rdb), weftredis.BusMaxLen(10))
	s, err := service.New("orders", service.WithGetenv(envOf(map[string]string{"APP_ENV": "test", "PORT": "0", "GRPC_PORT": "0"})),
		service.WithRegistry(reg), service.With(d))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := s.Subscribe("trim", func(context.Context, bus.Message) error {
		return bus.Permanent(errors.New("always dead"))
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Shutdown(context.Background()) }()
	// Publish in batches and let the handler dead-letter each batch, so
	// every message reaches the dead-letter stream (none is trimmed away
	// unread) and both streams outgrow the cap many times over.
	const n, batch = 1000, 50
	for i := 0; i < n; i += batch {
		var last string
		for j := 0; j < batch; j++ {
			if last, err = s.Publish(ctx, "trim", i+j); err != nil {
				t.Fatal(err)
			}
		}
		drained := eventually(10*time.Second, func() bool {
			g, err := rdb.XInfoGroups(ctx, "bus:trim").Result()
			return err == nil && len(g) == 1 && g[0].LastDeliveredID == last && g[0].Pending == 0
		})
		if !drained {
			t.Fatalf("the handler did not drain the batch at %d", i)
		}
	}
	length, _ := rdb.XLen(ctx, "bus:trim").Result()
	dead, _ := rdb.XLen(ctx, "bus:trim:dlq").Result()
	if length < 10 || length >= n/2 || dead < 10 || dead >= n/2 {
		t.Fatalf("XLEN stream = %d, dead letters = %d; want each at least 10 and far fewer than %d", length, dead, n)
	}
}

// Before Redis 7 the server reports no lag, and go-redis would read that
// as 0 (nothing waiting): Backlog says -1 (unknown) instead.
func TestBacklogLagUnknownBeforeRedis7(t *testing.T) {
	for _, c := range []struct {
		info string
		want int64
	}{
		{"# Server\r\nredis_version:6.2.14\r\nredis_mode:standalone\r\n", -1},
		{"# Server\r\nredis_version:7.2.4\r\n", 0},
		{"# Server\r\n", 0}, // no version: trust the reply
	} {
		if got := weftredis.LagFor(c.info, 0); got != c.want {
			t.Errorf("lag with INFO %q = %d, want %d", c.info, got, c.want)
		}
	}
}
