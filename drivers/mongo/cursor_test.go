package mongo_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	weftmongo "github.com/omarmaarouf18/weft/drivers/mongo"
	"go.mongodb.org/mongo-driver/v2/bson"
	gomongo "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type item struct {
	ID    string            `bson:"_id"`
	Name  string            `bson:"name"`
	Data  map[string]string `bson:"data"`
	Bytes []byte            `bson:"bytes"`
	Raw   bson.Raw          `bson:"raw"`
	Any   any               `bson:"any"`
	At    time.Time         `bson:"at"`
}

func items(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = bson.M{
			"_id": fmt.Sprintf("%04d", i), "name": fmt.Sprintf("item %d", i), "data": bson.M{"k": fmt.Sprint(i)},
			"bytes": []byte{byte(i), 1}, "raw": bson.M{"i": i}, "any": bson.M{"i": i}, "at": time.UnixMilli(int64(i)),
		}
	}
	return out
}

func cursor(t testing.TB, docs []any) *gomongo.Cursor {
	t.Helper()
	cur, err := gomongo.NewCursorFromDocuments(docs, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return cur
}

func TestAllMatchesTheDriver(t *testing.T) {
	var want []item
	if err := cursor(t, items(30)).All(t.Context(), &want); err != nil {
		t.Fatal(err)
	}
	got, err := weftmongo.All[item](t.Context(), cursor(t, items(30)))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	ptrs, err := weftmongo.All[*item](t.Context(), cursor(t, items(30)))
	if err != nil {
		t.Fatal(err)
	}
	for i, p := range ptrs {
		if !reflect.DeepEqual(*p, want[i]) {
			t.Fatalf("element %d: got %+v, want %+v", i, *p, want[i])
		}
	}
}

func TestAllEmptyIsAnEmptyJSONArray(t *testing.T) {
	got, err := weftmongo.All[item](t.Context(), cursor(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(got); string(b) != "[]" {
		t.Fatalf("encodes as %s, want []", b)
	}
}

func TestAllReportsADecodeError(t *testing.T) {
	got, err := weftmongo.All[item](t.Context(), cursor(t, []any{bson.M{"_id": "a"}, bson.M{"_id": "b", "name": 7}}))
	if err == nil || got != nil {
		t.Fatalf("got %v, err %v; want an error and no partial result", got, err)
	}
}

func TestAllReusesDecodingBuffers(t *testing.T) {
	const n = 50
	perDoc := func(read func(*gomongo.Cursor)) int64 {
		return testing.Benchmark(func(b *testing.B) {
			for b.Loop() {
				b.StopTimer()
				cur := cursor(b, items(n))
				b.StartTimer()
				read(cur)
			}
		}).AllocedBytesPerOp() / n
	}
	got := perDoc(func(c *gomongo.Cursor) { _, _ = weftmongo.All[item](context.Background(), c) })
	if got >= 4096 {
		t.Fatalf("%d bytes allocated per small document, want less than one 4 KiB read buffer", got)
	}
}

// TestAllOnRealMongo reads several batches, and fails when the server goes
// away or the context ends in between.
func TestAllOnRealMongo(t *testing.T) {
	uri := os.Getenv("TEST_MONGO_URI")
	if uri == "" {
		t.Skip("TEST_MONGO_URI not set")
	}
	client, db, err := weftmongo.Connect(t.Context(), uri, "weft_cursor_test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Drop(context.Background()); _ = client.Disconnect(context.Background()) })
	c := db.Collection("items")
	if _, err := c.InsertMany(t.Context(), items(25)); err != nil {
		t.Fatal(err)
	}
	find := func(ctx context.Context) *gomongo.Cursor {
		cur, err := c.Find(ctx, bson.M{}, options.Find().SetSort(bson.M{"_id": 1}).SetBatchSize(10))
		if err != nil {
			t.Fatal(err)
		}
		return cur
	}
	got, err := weftmongo.All[item](t.Context(), find(t.Context()))
	if err != nil {
		t.Fatal(err)
	}
	var want []item
	if err := find(t.Context()).All(t.Context(), &want); err != nil {
		t.Fatal(err)
	}
	if len(got) != 25 || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %d items %+v\nwant %+v", len(got), got, want)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cur := find(ctx)
	cancel()
	if got, err := weftmongo.All[item](ctx, cur); err == nil || got != nil {
		t.Fatalf("got %d items, err %v; want an error for a cut-off result", len(got), err)
	} else if !strings.Contains(err.Error(), "context canceled") {
		t.Fatal(err)
	}
}
