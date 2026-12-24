package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/drivers/mongo"
	"github.com/omarmaarouf18/weft/kit/bus"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
	"github.com/omarmaarouf18/weft/kit/testutil"
)

// lostReply stores every notification but reports a timeout for the first
// one, as a database does when its answer is lost.
type lostReply struct {
	Store
	calls atomic.Int32
}

func (s *lostReply) Insert(ctx context.Context, n *Notification) error {
	if err := s.Store.Insert(ctx, n); err != nil {
		return err
	}
	if s.calls.Add(1) == 1 {
		return errors.New("timeout: the write may have succeeded")
	}
	return nil
}

// A redelivered "notifications.send" message stays one notification, also
// when the first attempt stored it and then failed. Two messages with the
// same content stay two.
func TestRedeliveredMessageIsStoredOnce(t *testing.T) {
	stores := map[string]func(t *testing.T) Store{
		"memory": func(*testing.T) Store { return NewMemoryStore() },
		"mongo": func(t *testing.T) Store {
			uri := os.Getenv("TEST_MONGO_URI")
			if uri == "" {
				t.Skip("TEST_MONGO_URI not set (CI runs this against a real MongoDB)")
			}
			ctx := context.Background()
			c, db, err := mongo.Connect(ctx, uri, fmt.Sprintf("weft_notification_test_%d", time.Now().UnixNano()))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Drop(ctx); _ = c.Disconnect(ctx) })
			st, err := NewMongoStore(ctx, db)
			if err != nil {
				t.Fatal(err)
			}
			return st
		},
	}
	for name, open := range stores {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			tk := testutil.NewTokens(t)
			env := map[string]string{"APP_ENV": "test", "JWT_PUBLIC_KEYS": tk.PublicKeys}
			s, err := service.New("notification", service.WithGetenv(func(k string) string { return env[k] }), service.WithRegistry(obs.NewRegistry()))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Shutdown(ctx) })
			n, _, err := build(s, nil)
			if err != nil {
				t.Fatal(err)
			}
			st := &lostReply{Store: open(t)}
			n.st = st
			if err := n.consume(bus.ClaimIdle(50 * time.Millisecond)); err != nil {
				t.Fatal(err)
			}

			req := Request{UserID: "alice", Title: "Welcome", Data: map[string]string{"order": "42"}}
			for i := 0; i < 2; i++ {
				if _, err := s.Publish(ctx, "notifications.send", req); err != nil {
					t.Fatal(err)
				}
			}
			// Two messages, one of them delivered twice.
			for deadline := time.Now().Add(5 * time.Second); st.calls.Load() < 3; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("%d deliveries, want 3", st.calls.Load())
				}
			}
			items, err := st.List(ctx, "alice", "", 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(items) != 2 || items[0].ID == items[1].ID {
				t.Fatalf("inbox has %d items, want one per message", len(items))
			}
		})
	}
}

// Inserting an id again keeps the stored item and hands it back, so the live
// push of a redelivery shows what the inbox shows.
func TestInsertAgainReturnsTheStoredItem(t *testing.T) {
	st, ctx := NewMemoryStore(), context.Background()
	first := &Notification{ID: "n1", UserID: "alice", Title: "Welcome", CreatedAt: time.Now().Add(-time.Minute)}
	if err := st.Insert(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkRead(ctx, "alice", "n1"); err != nil {
		t.Fatal(err)
	}
	again := &Notification{ID: "n1", UserID: "alice", Title: "Welcome", CreatedAt: time.Now()}
	if err := st.Insert(ctx, again); err != nil {
		t.Fatal(err)
	}
	if !again.Read || !again.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("second insert = %+v, want the stored item", again)
	}
	if n, _ := st.Unread(ctx, "alice"); n != 0 {
		t.Fatalf("unread = %d after a redelivery of a read notification, want 0", n)
	}
}
