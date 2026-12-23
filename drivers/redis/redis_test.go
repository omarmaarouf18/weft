package redis_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	weftredis "github.com/omarmaarouf18/weft/drivers/redis"
	"github.com/omarmaarouf18/weft/kit/bus"
	"github.com/omarmaarouf18/weft/kit/bus/bustest"
	"github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/kv/kvtest"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/pubsub"
	"github.com/omarmaarouf18/weft/kit/pubsub/pubsubtest"
	"github.com/omarmaarouf18/weft/kit/ratelimit/ratelimittest"
	"github.com/omarmaarouf18/weft/kit/service"
	goredis "github.com/redis/go-redis/v9"
)

func client(t *testing.T, mr *miniredis.Miniredis) *goredis.Client {
	t.Helper()
	c := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestBusConformance(t *testing.T) {
	bustest.Run(t, func(t *testing.T) (bus.Bus, bus.Bus) {
		mr := miniredis.RunT(t)
		return weftredis.NewBus(client(t, mr), weftredis.BusOptions{}), weftredis.NewBus(client(t, mr), weftredis.BusOptions{})
	})
}

func TestBusDrainConformance(t *testing.T) {
	bustest.RunDrain(t, func(t *testing.T) (bus.Bus, bus.Bus) {
		mr := miniredis.RunT(t)
		return weftredis.NewBus(client(t, mr), weftredis.BusOptions{}), weftredis.NewBus(client(t, mr), weftredis.BusOptions{})
	})
}

func TestKVConformance(t *testing.T) {
	kvtest.RunGetMany(t, func(t *testing.T) kvtest.Harness {
		mr := miniredis.RunT(t)
		return kvtest.Harness{Store: weftredis.NewKV(client(t, mr), "test:"), Advance: mr.FastForward}
	})
	kvtest.RunSetNX(t, func(t *testing.T) kvtest.Harness {
		mr := miniredis.RunT(t)
		return kvtest.Harness{Store: weftredis.NewKV(client(t, mr), "test:"), Advance: mr.FastForward}
	})
	kvtest.Run(t, func(t *testing.T) kvtest.Harness {
		mr := miniredis.RunT(t)
		return kvtest.Harness{Store: weftredis.NewKV(client(t, mr), "test:"), Advance: mr.FastForward}
	})
}

func TestPubSubConformance(t *testing.T) {
	pubsubtest.Run(t, func(t *testing.T) (pubsub.PubSub, pubsub.PubSub) {
		mr := miniredis.RunT(t)
		return weftredis.NewPubSub(client(t, mr)), weftredis.NewPubSub(client(t, mr))
	})
}

func TestPubSubSkipOwnConformance(t *testing.T) {
	pubsubtest.RunSkipOwn(t, func(t *testing.T) (pubsub.PubSub, pubsub.PubSub) {
		mr := miniredis.RunT(t)
		return weftredis.NewPubSub(client(t, mr)), weftredis.NewPubSub(client(t, mr))
	})
}

func TestPubSubIsComparable(t *testing.T) {
	a := weftredis.NewPubSub(nil)
	if *a == *weftredis.NewPubSub(nil) {
		t.Fatal("two PubSubs must be distinct instances")
	}
}

func TestLimitsConformance(t *testing.T) {
	ratelimittest.Run(t, func(t *testing.T) ratelimittest.Harness {
		mr := miniredis.RunT(t)
		return ratelimittest.Harness{Store: weftredis.NewLimits(client(t, mr)), Advance: mr.FastForward}
	})
}

// A pattern prefix with glob characters must match literally.
func TestPubSubPrefixIsLiteral(t *testing.T) {
	mr := miniredis.RunT(t)
	ps := weftredis.NewPubSub(client(t, mr))
	var got atomic.Int32
	sub, err := ps.Subscribe(context.Background(), func(string, []byte) { got.Add(1) }, "a[1]*")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	_ = ps.Publish(context.Background(), "a1x", []byte("glob would match"))
	_ = ps.Publish(context.Background(), "a[1]x", []byte("literal"))
	deadline := time.Now().Add(2 * time.Second)
	for got.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if n := got.Load(); n != 1 {
		t.Fatalf("got %d messages, want only the literal match", n)
	}
}

// A consumer that read a message and died without acking: another
// instance claims it after ClaimIdle.
func TestCrashedInstanceMessagesAreClaimed(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := client(t, mr)
	ctx := context.Background()
	b := weftredis.NewBus(rdb, weftredis.BusOptions{})
	defer b.Close()
	if err := rdb.XGroupCreateMkStream(ctx, "bus:t", "g", "$").Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Publish(ctx, "t", []byte("orphan")); err != nil {
		t.Fatal(err)
	}
	if err := rdb.XReadGroup(ctx, &goredis.XReadGroupArgs{Group: "g", Consumer: "dead", Streams: []string{"bus:t", ">"}, Count: 1}).Err(); err != nil {
		t.Fatal(err)
	}
	got := make(chan bus.Message, 1)
	if err := b.Subscribe(ctx, "t", "g", func(_ context.Context, m bus.Message) error { got <- m; return nil }, bus.ClaimIdle(50*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-got:
		if string(m.Data) != "orphan" || m.Attempt != 2 {
			t.Fatalf("claimed %q attempt %d", m.Data, m.Attempt)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("orphaned message was never claimed")
	}
}

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func newService(t *testing.T, env map[string]string, d *weftredis.Driver) (*service.Service, error) {
	t.Helper()
	m := map[string]string{"APP_ENV": "test", "PORT": "0", "GRPC_PORT": "0"}
	for k, v := range env {
		m[k] = v
	}
	return service.New("orders", service.WithGetenv(envOf(m)), service.WithRegistry(obs.NewRegistry()), service.With(d))
}

func TestDriverProvidesEverythingAndReportsReadiness(t *testing.T) {
	mr := miniredis.RunT(t)
	d := weftredis.New(weftredis.Required())
	s, err := newService(t, map[string]string{"REDIS_URI": "redis://" + mr.Addr()}, d)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := bus.Unwrap(s.Bus).(*weftredis.Bus); !ok || s.KV == nil || s.PubSub == nil || s.Limits == nil {
		t.Fatalf("capabilities: bus %T kv %T pubsub %T limits %T", s.Bus, s.KV, s.PubSub, s.Limits)
	}
	if d.Client() == nil {
		t.Fatal("Client() is nil after start")
	}
	var got atomic.Value
	if err := s.Subscribe("orders.created", func(_ context.Context, m bus.Message) error {
		got.Store(string(m.Data))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Publish(context.Background(), "orders.created", map[string]string{"id": "o1"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for got.Load() == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if v, _ := got.Load().(string); v != `{"id":"o1"}` {
		t.Fatalf("received %q", v)
	}
	_, port, _ := strings.Cut(s.Addr(), "]:")
	if port == "" {
		_, port, _ = strings.Cut(s.Addr(), ":")
	}
	resp, err := http.Get("http://127.0.0.1:" + port + "/readyz")
	if err != nil {
		t.Fatal(err)
	}
	var rd struct{ Checks map[string]string }
	_ = json.NewDecoder(resp.Body).Decode(&rd)
	resp.Body.Close()
	if resp.StatusCode != 200 || rd.Checks["redis"] != "ok" {
		t.Fatalf("readyz: %d %v", resp.StatusCode, rd.Checks)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestDriverProvideSubset(t *testing.T) {
	mr := miniredis.RunT(t)
	s, err := newService(t, map[string]string{"REDIS_URI": "redis://" + mr.Addr()},
		weftredis.New(weftredis.Provide(weftredis.CapKV, weftredis.CapLimits)))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	if s.ProvidedBy("kv") != "redis" || s.ProvidedBy("ratelimit") != "redis" || s.ProvidedBy("pubsub") != "" || s.ProvidedBy("bus") != "" {
		t.Fatalf("subset not honoured: kv by %q, ratelimit by %q, pubsub by %q, bus by %q",
			s.ProvidedBy("kv"), s.ProvidedBy("ratelimit"), s.ProvidedBy("pubsub"), s.ProvidedBy("bus"))
	}
}

func TestRequiredOutsideDev(t *testing.T) {
	_, err := service.New("orders", service.WithGetenv(envOf(map[string]string{"APP_ENV": "production"})),
		service.WithRegistry(obs.NewRegistry()), service.With(weftredis.New(weftredis.Required())))
	if err == nil || !strings.Contains(err.Error(), "REDIS_URI is required outside dev") {
		t.Fatalf("err = %v", err)
	}
}

func TestUnconfiguredOptionalDriverIsIdle(t *testing.T) {
	s, err := newService(t, nil, weftredis.New())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	for _, c := range []string{"bus", "kv", "pubsub", "ratelimit"} {
		if by := s.ProvidedBy(c); by != "" {
			t.Fatalf("an unconfigured driver must not provide anything; %s by %q", c, by)
		}
	}
}

func TestWithClientIsNotClosed(t *testing.T) {
	mr := miniredis.RunT(t)
	c := client(t, mr)
	s, err := newService(t, nil, weftredis.New(weftredis.WithClient(c)))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("injected client was closed: %v", err)
	}
}

func TestConnectSentinelNeedsAMaster(t *testing.T) {
	if _, err := weftredis.Connect(context.Background(), weftredis.ConnectOptions{}); err == nil {
		t.Fatal("expected an error without a URI")
	}
	mr := miniredis.RunT(t)
	c, err := weftredis.Connect(context.Background(), weftredis.ConnectOptions{URI: mr.Addr()})
	if err != nil {
		t.Fatalf("plain host:port: %v", err)
	}
	_ = c.Close()
}

// TestProvidesTellsTheServiceWhatOpenWillOffer: the service refuses, before
// connecting and in -check-env, a production configuration with no bus
// driver, so the driver must report its capabilities after Configure alone.
func TestProvidesTellsTheServiceWhatOpenWillOffer(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		opts []weftredis.Option
		want []string
	}{
		{"not configured", nil, nil, nil},
		{"uri", map[string]string{"REDIS_URI": "redis://localhost:6379/0"}, nil, []string{"bus", "kv", "pubsub", "ratelimit"}},
		{"sentinel", map[string]string{"REDIS_SENTINEL_ADDRS": "s1:26379"}, nil, []string{"bus", "kv", "pubsub", "ratelimit"}},
		{"limited", map[string]string{"REDIS_URI": "redis://localhost:6379/0"}, []weftredis.Option{weftredis.Provide(weftredis.CapLimits)}, []string{"ratelimit"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := weftredis.New(c.opts...)
			d.Configure(config.FromMap(c.env), service.Config{Dev: true})
			var p service.Provider = d
			if got := p.Provides(); strings.Join(got, ",") != strings.Join(c.want, ",") {
				t.Fatalf("Provides() = %v, want %v", got, c.want)
			}
		})
	}
}
