package redis_test

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	weftredis "github.com/omarmaarouf18/weft/drivers/redis"
	"github.com/omarmaarouf18/weft/kit/bus"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
)

// Redis keys and stream fields are shared by every instance of a deployment, and a rolling upgrade
// runs two versions against the same data, so they are a format (docs/COMPATIBILITY.md,
// "Persisted and wire formats"): the stream and dead-letter stream of a topic, their entry fields,
// the key prefix of the kv store, and the two rate-limit keys. testdata/layout.golden lists what
// v1.0 leaves in Redis after the operations below. If a test here fails, a layout changed, which v1
// does not do; if a change is ever intended, regenerate with
//
//	go test ./drivers/redis -run TestGolden -update
//
// from the drivers/redis directory and read the diff as a breaking change.

var update = flag.Bool("update", false, "rewrite testdata/layout.golden")

// layout lists every key with its type and, for streams, the field names of each entry.
func layout(mr *miniredis.Miniredis) string {
	keys := mr.Keys()
	sort.Strings(keys)
	var lines []string
	for _, k := range keys {
		typ := mr.Type(k)
		line := k + "\t" + typ
		if typ == "stream" {
			entries, _ := mr.Stream(k)
			for _, e := range entries {
				var fields []string
				for i := 0; i < len(e.Values); i += 2 {
					fields = append(fields, e.Values[i])
				}
				sort.Strings(fields)
				line += "\t" + strings.Join(fields, ",")
			}
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n") + "\n"
}

// TestGoldenLayout: the keys and fields the driver writes today are the ones v1.0 wrote.
func TestGoldenLayout(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := client(t, mr)
	ctx := context.Background()

	b := weftredis.NewBus(rdb, weftredis.BusOptions{})
	t.Cleanup(func() { _ = b.Close() })
	if _, err := b.Publish(ctx, "orders.created", []byte(`{"id":1}`), bus.WithKey("order-1"), bus.WithHeader("x", "y")); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	var once sync.Once
	if err := b.Subscribe(ctx, "orders.created", "billing", func(context.Context, bus.Message) error {
		once.Do(wg.Done)
		return bus.Permanent(fmt.Errorf("poison")) // straight to the dead-letter stream
	}, bus.FromStart()); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	deadline := time.Now().Add(5 * time.Second)
	for len(mr.Keys()) < 2 || !hasKey(mr, "bus:orders.created:dlq") {
		if time.Now().After(deadline) {
			t.Fatalf("the message was not dead-lettered; keys: %v", mr.Keys())
		}
		time.Sleep(10 * time.Millisecond)
	}

	kv := weftredis.NewKV(rdb, "app:")
	if err := kv.Set(ctx, "greeting", []byte("hi"), time.Hour); err != nil {
		t.Fatal(err)
	}

	limits := weftredis.NewLimits(rdb)
	p := ratelimit.Policy{Limit: 1, Window: time.Minute, Lockout: time.Minute, MaxLockout: time.Hour}
	for i := 0; i < 3; i++ { // the second event passes the limit and starts a lockout
		if _, err := limits.Record(ctx, "ip-1", p); err != nil {
			t.Fatal(err)
		}
	}

	got := layout(mr)
	path := filepath.Join("testdata", "layout.golden")
	if *update {
		if err := os.MkdirAll("testdata", 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path) // #nosec G304 -- fixed fixture path
	if err != nil {
		t.Fatalf("%v: run go test -run TestGolden -update to create it", err)
	}
	if got != string(want) {
		t.Fatalf("the Redis layout changed.\n got:\n%s\nwant (v1.0):\n%s", got, want)
	}
}

func hasKey(mr *miniredis.Miniredis, k string) bool {
	for _, have := range mr.Keys() {
		if have == k {
			return true
		}
	}
	return false
}

// TestGoldenDataStillRead: entries laid out as v1.0 wrote them, put in Redis by hand, are read by
// today's driver: a live stream, a dead-letter stream and a kv value.
func TestGoldenDataStillRead(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := client(t, mr)
	ctx := context.Background()

	// A published message: d data, k key, h headers (JSON), t publish time in milliseconds.
	if _, err := mr.XAdd("bus:legacy.topic", "1700000000000-0", []string{"d", `{"n":1}`, "k", "key-1", "h", `{"x":"y"}`, "t", "1700000000123"}); err != nil {
		t.Fatal(err)
	}
	// A dead letter: the message's own fields plus id (original entry), g (group), r (reason), a (attempts).
	if _, err := mr.XAdd("bus:legacy.topic:dlq", "1700000000001-0", []string{"id", "1700000000000-0", "g", "billing", "r", "poison", "a", "5", "d", `{"n":1}`, "k", "key-1", "h", `{"x":"y"}`, "t", "1700000000123"}); err != nil {
		t.Fatal(err)
	}

	b := weftredis.NewBus(rdb, weftredis.BusOptions{})
	t.Cleanup(func() { _ = b.Close() })

	got := make(chan bus.Message, 1)
	if err := b.Subscribe(ctx, "legacy.topic", "g1", func(_ context.Context, m bus.Message) error { got <- m; return nil }, bus.FromStart()); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-got:
		if string(m.Data) != `{"n":1}` || m.Key != "key-1" || m.Headers["x"] != "y" || m.PublishedAt.UnixMilli() != 1700000000123 {
			t.Fatalf("message read back differently: %+v", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the v1.0 message was not delivered")
	}

	dl, err := b.DeadLetters(ctx, "legacy.topic", 10)
	if err != nil || len(dl) != 1 {
		t.Fatalf("DeadLetters = %v, %v", dl, err)
	}
	if dl[0].Group != "billing" || dl[0].Reason != "poison" || dl[0].Attempt != 5 || dl[0].ID != "1700000000000-0" || string(dl[0].Data) != `{"n":1}` {
		t.Fatalf("dead letter read back differently: %+v", dl[0])
	}

	// A kv value under the prefix is found by Get, and a lockout written by v1.0 is honoured.
	if err := mr.Set("app:greeting", "hi"); err != nil {
		t.Fatal(err)
	}
	v, ok, err := weftredis.NewKV(rdb, "app:").Get(ctx, "greeting")
	if err != nil || !ok || string(v) != "hi" {
		t.Fatalf("kv Get = %q, %v, %v", v, ok, err)
	}
	if err := mr.Set("ratelimit:lockout:ip-9", "1"); err != nil {
		t.Fatal(err)
	}
	mr.SetTTL("ratelimit:lockout:ip-9", time.Minute)
	if d, err := weftredis.NewLimits(rdb).Locked(ctx, "ip-9"); err != nil || d <= 0 {
		t.Fatalf("Locked = %v, %v; want a lockout", d, err)
	}
}
