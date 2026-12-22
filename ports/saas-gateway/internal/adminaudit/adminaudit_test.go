package adminaudit

import (
	"context"
	"os"
	"testing"
	"time"

	weftmongo "github.com/omarmaarouf18/weft/drivers/mongo"
	"github.com/omarmaarouf18/weft/kit/testutil"
)

func stores(t *testing.T) map[string]func(t *testing.T) *Store {
	out := map[string]func(t *testing.T) *Store{"memory": func(*testing.T) *Store { return NewMemory() }}
	uri := os.Getenv("TEST_MONGO_URI")
	if uri == "" {
		t.Log("TEST_MONGO_URI unset: the MongoDB store is not exercised here (CI runs it)")
		return out
	}
	out["mongo"] = func(t *testing.T) *Store {
		ctx := context.Background()
		client, db, err := weftmongo.Connect(ctx, uri, testutil.ID("gateway_audit"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Drop(ctx); _ = client.Disconnect(ctx) })
		return NewMongo(db)
	}
	return out
}

func TestStoreContract(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for name, mk := range stores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := mk(t)
			for i, r := range []Record{
				{ID: "a", ActorID: "rev-1", Action: ActionVersionUpdate, TargetID: "global", CreatedAt: base},
				{ID: "b", ActorID: "rev-2", Action: ActionVersionUpdate, TargetID: "global", CreatedAt: base.Add(time.Hour)},
				{ID: "c", ActorID: "rev-1", Action: "other.thing", TargetID: "x", CreatedAt: base.Add(2 * time.Hour)},
			} {
				r.Source, r.RequestID = "api-gateway", "req"
				if err := s.Append(ctx, r); err != nil {
					t.Fatalf("append %d: %v", i, err)
				}
			}
			hour := base.Add(time.Hour)
			for _, c := range []struct {
				name  string
				f     Filter
				limit int64
				want  []string
				total int64
			}{
				{"all, newest first", Filter{}, 10, []string{"c", "b", "a"}, 3},
				{"limit keeps the total", Filter{}, 2, []string{"c", "b"}, 3},
				{"actor", Filter{ActorID: "rev-1"}, 10, []string{"c", "a"}, 2},
				{"action", Filter{Action: ActionVersionUpdate}, 10, []string{"b", "a"}, 2},
				{"target", Filter{TargetID: "x"}, 10, []string{"c"}, 1},
				{"from is inclusive", Filter{From: &hour}, 10, []string{"c", "b"}, 2},
				{"to is inclusive", Filter{To: &hour}, 10, []string{"b", "a"}, 2},
				{"nothing", Filter{ActorID: "nobody"}, 10, []string{}, 0},
			} {
				got, total, err := s.List(ctx, c.f, c.limit)
				if err != nil {
					t.Fatalf("%s: %v", c.name, err)
				}
				var ids []string
				for _, r := range got {
					ids = append(ids, r.ID)
				}
				if len(ids) != len(c.want) || total != c.total {
					t.Errorf("%s: %v (total %d), want %v (total %d)", c.name, ids, total, c.want, c.total)
					continue
				}
				for i := range ids {
					if ids[i] != c.want[i] {
						t.Errorf("%s: %v, want %v", c.name, ids, c.want)
						break
					}
				}
			}
		})
	}
}
