package redis_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"

	weftredis "github.com/omarmaarouf18/weft/drivers/redis"
	"github.com/omarmaarouf18/weft/kit/bus"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
)

// testdata/golden-v1/layout.json was written by v1.0 and is never
// regenerated (see its README). These tests fail on any change to the Redis
// layout of the bus, the dead letters, the rate limits or the kv store.

type goldenEntry struct {
	Stream string            `json:"stream"`
	ID     string            `json:"id"`
	Fields map[string]string `json:"fields"`
}

type goldenLayout struct {
	Bus        goldenEntry       `json:"bus_entry"`
	DeadLetter goldenEntry       `json:"dead_letter_entry"`
	Strings    map[string]string `json:"strings"`
}

const (
	goldenTopic = "orders.created"
	goldenGroup = "billing"
)

func loadLayout(t *testing.T) goldenLayout {
	t.Helper()
	b, err := os.ReadFile("testdata/golden-v1/layout.json")
	if err != nil {
		t.Fatal(err)
	}
	var l goldenLayout
	if err := json.Unmarshal(b, &l); err != nil {
		t.Fatal(err)
	}
	return l
}

func addRaw(t *testing.T, rdb *goredis.Client, stream string, fields map[string]string) {
	t.Helper()
	vals := map[string]any{}
	for k, v := range fields {
		vals[k] = v
	}
	if err := rdb.XAdd(context.Background(), &goredis.XAddArgs{Stream: stream, Values: vals}).Err(); err != nil {
		t.Fatal(err)
	}
}

func rawEntry(t *testing.T, rdb *goredis.Client, stream string) goredis.XMessage {
	t.Helper()
	xs, err := rdb.XRange(context.Background(), stream, "-", "+").Result()
	if err != nil || len(xs) != 1 {
		t.Fatalf("%s holds %v, %v; want one entry", stream, xs, err)
	}
	return xs[0]
}

// sameFields compares an entry with the fixture: the same field names, and
// the same values except those listed (which depend on the time).
func sameFields(t *testing.T, what string, got map[string]any, want map[string]string, timeDependent ...string) {
	t.Helper()
	if g, w := slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)); !reflect.DeepEqual(g, w) {
		t.Errorf("%s fields = %v, v1.0 wrote %v", what, g, w)
	}
	for k, v := range want {
		if slices.Contains(timeDependent, k) {
			continue
		}
		if got[k] != v {
			t.Errorf("%s field %s = %v, v1.0 wrote %q", what, k, got[k], v)
		}
	}
}

func wantMessage(t *testing.T, what string, m bus.Message, e goldenEntry) {
	t.Helper()
	ms, _ := strconv.ParseInt(e.Fields["t"], 10, 64)
	var hdr map[string]string
	_ = json.Unmarshal([]byte(e.Fields["h"]), &hdr)
	if string(m.Data) != e.Fields["d"] || m.Key != e.Fields["k"] || !m.PublishedAt.Equal(time.UnixMilli(ms)) {
		t.Errorf("%s: data %q, key %q, published %v; want %q, %q, %v", what, m.Data, m.Key, m.PublishedAt, e.Fields["d"], e.Fields["k"], time.UnixMilli(ms))
	}
	for k, v := range hdr {
		if m.Headers[k] != v {
			t.Errorf("%s: header %s = %q, want %q", what, k, m.Headers[k], v)
		}
	}
}

// TestGoldenRedisDataIsStillRead: entries, dead letters, rate-limit keys and
// kv values written by v1.0 are read by this version.
func TestGoldenRedisDataIsStillRead(t *testing.T) {
	l := loadLayout(t)
	ctx := context.Background()
	rdb := client(t, miniredis.RunT(t))
	b := weftredis.NewBus(rdb, weftredis.BusOptions{})
	defer b.Close()

	got := make(chan bus.Message, 1)
	if err := b.Subscribe(ctx, goldenTopic, goldenGroup, func(_ context.Context, m bus.Message) error {
		got <- m
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	addRaw(t, rdb, l.Bus.Stream, l.Bus.Fields)
	select {
	case m := <-got:
		wantMessage(t, "a v1.0 entry", m, l.Bus)
		if m.Attempt != 1 {
			t.Errorf("attempt = %d, want 1", m.Attempt)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a v1.0 stream entry was not delivered")
	}

	addRaw(t, rdb, l.DeadLetter.Stream, l.DeadLetter.Fields)
	dl, err := b.DeadLetters(ctx, goldenTopic, 10)
	if err != nil || len(dl) != 1 {
		t.Fatalf("v1.0 dead letters: %v, %v", dl, err)
	}
	wantMessage(t, "a v1.0 dead letter", dl[0].Message, l.DeadLetter)
	if dl[0].ID != l.DeadLetter.Fields["id"] || dl[0].Group != goldenGroup || dl[0].Reason != l.DeadLetter.Fields["r"] || strconv.Itoa(dl[0].Attempt) != l.DeadLetter.Fields["a"] {
		t.Errorf("dead letter = %+v, want id %s, group %s, reason %q, attempt %s", dl[0], l.DeadLetter.Fields["id"], goldenGroup, l.DeadLetter.Fields["r"], l.DeadLetter.Fields["a"])
	}

	for k, v := range l.Strings {
		if err := rdb.Set(ctx, k, v, time.Hour).Err(); err != nil {
			t.Fatal(err)
		}
	}
	limits := weftredis.NewLimits(rdb)
	if d, err := limits.Locked(ctx, "login:golden"); err != nil || d <= 0 {
		t.Errorf("a v1.0 lockout reads as %v, %v; want locked", d, err)
	}
	// v1.0 counted 2 events; a third over a limit of 2 locks.
	if res, err := limits.Record(ctx, "verify:golden", ratelimit.Policy{Limit: 2, Window: time.Hour, Lockout: time.Minute, MaxLockout: time.Minute, KeepCount: true}); err != nil || !res.Locked {
		t.Errorf("a v1.0 count was not continued: %+v, %v", res, err)
	}
	if v, ok, err := weftredis.NewKV(rdb, "").Get(ctx, "jwt:sid:s-golden"); err != nil || !ok || string(v) != l.Strings["jwt:sid:s-golden"] {
		t.Errorf("a v1.0 kv value reads as %q, %v, %v", v, ok, err)
	}
}

// TestGoldenRedisLayoutIsUnchanged: this version writes the same keys and
// fields v1.0 wrote.
func TestGoldenRedisLayoutIsUnchanged(t *testing.T) {
	l := loadLayout(t)
	ctx := context.Background()
	mr := miniredis.RunT(t)
	rdb := client(t, mr)
	b := weftredis.NewBus(rdb, weftredis.BusOptions{})
	defer b.Close()

	if err := b.Subscribe(ctx, goldenTopic, goldenGroup, func(context.Context, bus.Message) error {
		return bus.Permanent(errors.New(l.DeadLetter.Fields["r"]))
	}); err != nil {
		t.Fatal(err)
	}
	var hdr map[string]string
	_ = json.Unmarshal([]byte(l.Bus.Fields["h"]), &hdr)
	opts := []bus.PublishOption{bus.WithKey(l.Bus.Fields["k"])}
	for k, v := range hdr {
		opts = append(opts, bus.WithHeader(k, v))
	}
	id, err := b.Publish(ctx, goldenTopic, []byte(l.Bus.Fields["d"]), opts...)
	if err != nil {
		t.Fatal(err)
	}
	e := rawEntry(t, rdb, l.Bus.Stream)
	sameFields(t, "stream entry", e.Values, l.Bus.Fields, "t")

	var dead goredis.XMessage
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if xs, _ := rdb.XRange(ctx, l.DeadLetter.Stream, "-", "+").Result(); len(xs) == 1 {
			dead = xs[0]
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if dead.ID == "" {
		t.Fatal("nothing was dead-lettered")
	}
	sameFields(t, "dead letter", dead.Values, l.DeadLetter.Fields, "t", "id")
	if dead.Values["id"] != id {
		t.Errorf("dead letter id field = %v, want the original entry id %s", dead.Values["id"], id)
	}

	limits := weftredis.NewLimits(rdb)
	p := ratelimit.Policy{Limit: 2, Window: time.Hour, Lockout: time.Hour, MaxLockout: time.Hour}
	for i := 0; i < 3; i++ {
		_, _ = limits.Record(ctx, "login:golden", p)
	}
	keep := ratelimit.Policy{Limit: 5, Window: time.Hour, Lockout: time.Hour, MaxLockout: time.Hour, KeepCount: true}
	for i := 0; i < 2; i++ {
		_, _ = limits.Record(ctx, "verify:golden", keep)
	}
	if err := weftredis.NewKV(rdb, "").Set(ctx, "jwt:sid:s-golden", []byte("1"), time.Hour); err != nil {
		t.Fatal(err)
	}
	strs := map[string]string{}
	for _, k := range mr.Keys() {
		if mr.Type(k) == "string" {
			strs[k], _ = mr.Get(k)
		}
	}
	if !reflect.DeepEqual(strs, l.Strings) {
		t.Errorf("plain keys = %v, v1.0 wrote %v", strs, l.Strings)
	}
}
