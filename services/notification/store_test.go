package main

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	weftmongo "github.com/omarmaarouf18/weft/drivers/mongo"
)

// TestStoreListPages runs on both stores: newest first, page by page, one
// user's items only.
func TestStoreListPages(t *testing.T) {
	t.Run("memory", func(t *testing.T) { listPages(t, NewMemoryStore()) })
	t.Run("mongo", func(t *testing.T) {
		uri := os.Getenv("TEST_MONGO_URI")
		if uri == "" {
			t.Skip("TEST_MONGO_URI not set")
		}
		client, db, err := weftmongo.Connect(t.Context(), uri, "weft_notification_store_test")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Drop(context.Background()); _ = client.Disconnect(context.Background()) })
		st, err := NewMongoStore(t.Context(), db)
		if err != nil {
			t.Fatal(err)
		}
		listPages(t, st)
	})
}

func listPages(t *testing.T, st Store) {
	at := time.Now().UTC().Truncate(time.Millisecond)
	for i := range 5 {
		for _, u := range []string{"alice", "bob"} {
			n := &Notification{ID: fmt.Sprintf("%s-%d", u, i), UserID: u, Title: fmt.Sprint(i), Data: map[string]string{"i": fmt.Sprint(i)},
				CreatedAt: at.Add(time.Duration(i/2) * time.Second)} // pairs share a time
			if err := st.Insert(t.Context(), n); err != nil {
				t.Fatal(err)
			}
		}
	}
	var got []string
	before := ""
	for range 4 {
		page, err := st.List(t.Context(), "alice", before, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range page {
			if n.UserID != "alice" || n.Data["i"] != n.Title || n.CreatedAt.Before(at) {
				t.Fatalf("item = %+v", n)
			}
			got = append(got, n.ID)
			before = n.ID
		}
	}
	if want := "[alice-4 alice-3 alice-2 alice-1 alice-0]"; fmt.Sprint(got) != want {
		t.Fatalf("got %v, want %s", got, want)
	}
	if page, err := st.List(t.Context(), "alice", "no-such-item", 2); err != nil || len(page) != 0 {
		t.Fatalf("unknown cursor: %v, %v", page, err)
	}
}
