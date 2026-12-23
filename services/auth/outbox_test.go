package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/bus"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/omarmaarouf18/weft/drivers/mongo"
)

// flakyBus keeps what is published and can be made unreachable.
type flakyBus struct {
	bus.Bus
	mu   sync.Mutex
	down bool
	sent []bus.Message
}

func (b *flakyBus) setDown(d bool) {
	b.mu.Lock()
	b.down = d
	b.mu.Unlock()
}

func (b *flakyBus) Publish(_ context.Context, topic string, data []byte, opts ...bus.PublishOption) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.down {
		return "", errOutage
	}
	b.sent = append(b.sent, bus.Message{Topic: topic, Key: bus.PublishSettings(opts...).Key, Data: data})
	return "1", nil
}

// created returns the user ids announced so far, in order.
func (b *flakyBus) created(t *testing.T) []string {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var ids []string
	for _, m := range b.sent {
		var p map[string]string
		if err := json.Unmarshal(m.Data, &p); err != nil {
			t.Fatal(err)
		}
		if m.Topic != "users.created" || m.Key != p["user_id"] || p["email"] == "" {
			t.Errorf("published %s key %q %v, want users.created keyed by the user id, with the address", m.Topic, m.Key, p)
		}
		ids = append(ids, p["user_id"])
	}
	return ids
}

// outboxStores runs f on every UserStore. endLease makes a claimed event of
// user id claimable again, as the passing of eventLease does.
func outboxStores(t *testing.T, f func(t *testing.T, users UserStore, endLease func(id string))) {
	t.Run("memory", func(t *testing.T) {
		m := NewMemoryUsers()
		f(t, m, func(id string) {
			m.mu.Lock()
			defer m.mu.Unlock()
			if _, owed := m.due[id]; owed {
				m.due[id] = time.Now().Add(-time.Second)
			}
		})
	})
	t.Run("mongo", func(t *testing.T) {
		m := realMongoUsers(t)
		f(t, m, func(id string) {
			_, err := m.c.UpdateOne(context.Background(), bson.M{"_id": id, fieldEventDue: bson.M{"$exists": true}},
				bson.M{"$set": bson.M{fieldEventDue: time.Now().Add(-time.Second)}})
			if err != nil {
				t.Fatal(err)
			}
		})
	})
}

// realMongoUsers is a store in a new database of the server in TEST_MONGO_URI
// (CI), dropped after the test.
func realMongoUsers(t *testing.T) *MongoUsers {
	t.Helper()
	uri := os.Getenv("TEST_MONGO_URI")
	if uri == "" {
		t.Skip("TEST_MONGO_URI not set")
	}
	ctx := context.Background()
	client, db, err := mongo.Connect(ctx, uri, "weft_auth_outbox_"+randomSecret()[:12])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Drop(ctx)
		_ = client.Disconnect(ctx)
	})
	m, err := NewMongoUsers(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// TestUsersCreatedSurvivesABusOutage: a user created while the bus is down
// signs in, and the event is published once the bus is back, once.
func TestUsersCreatedSurvivesABusOutage(t *testing.T) {
	outboxStores(t, func(t *testing.T, users UserStore, endLease func(string)) {
		h := newHarness(t)
		b := &flakyBus{Bus: h.a.svc.Bus, down: true}
		h.a.svc.Bus, h.a.users = b, users
		ctx := context.Background()

		_, _, alice := h.login("email", "alice@example.com")
		endLease(alice)
		h.a.drainOutbox(ctx) // still down
		b.setDown(false)
		h.a.drainOutbox(ctx)
		if got := b.created(t); len(got) != 0 {
			t.Fatalf("published %v while the failed attempt still holds the event", got)
		}
		endLease(alice)
		h.a.drainOutbox(ctx)
		if got := b.created(t); len(got) != 1 || got[0] != alice {
			t.Fatalf("published for %v, want [%s]", got, alice)
		}
		endLease(alice)
		h.a.drainOutbox(ctx)

		// With the bus up the sign-in publishes by itself and owes nothing.
		_, _, bob := h.login("email", "bob@example.com")
		endLease(bob)
		h.a.drainOutbox(ctx)
		h.login("email", "bob@example.com") // a returning user
		if got := b.created(t); len(got) != 2 || got[1] != bob {
			t.Fatalf("published for %v, want [%s %s]", got, alice, bob)
		}
	})
}

// TestUsersCreatedSurvivesACrash: the process dies right after the insert.
func TestUsersCreatedSurvivesACrash(t *testing.T) {
	outboxStores(t, func(t *testing.T, users UserStore, endLease func(string)) {
		ctx := context.Background()
		u, created, err := users.FindOrCreate(ctx, ChannelEmail, "carol@example.com", "user")
		if err != nil || !created {
			t.Fatalf("FindOrCreate = %v, %v", created, err)
		}
		if _, err := users.ClaimUnannounced(ctx); !errors.Is(err, errNotFound) {
			t.Fatalf("the event of a sign-in in progress could be claimed: %v", err)
		}
		endLease(u.ID)
		h := newHarness(t)
		b := &flakyBus{Bus: h.a.svc.Bus}
		h.a.svc.Bus, h.a.users = b, users
		h.a.drainOutbox(ctx)
		if got := b.created(t); len(got) != 1 || got[0] != u.ID {
			t.Fatalf("published for %v, want [%s]", got, u.ID)
		}
	})
}

// TestInstancesDoNotShareAnOwedEvent: instances draining at once publish
// each event one time.
func TestInstancesDoNotShareAnOwedEvent(t *testing.T) {
	outboxStores(t, func(t *testing.T, users UserStore, endLease func(string)) {
		ctx := context.Background()
		const n = 20
		for i := range n {
			u, _, err := users.FindOrCreate(ctx, ChannelEmail, string(rune('a'+i))+"@example.com", "user")
			if err != nil {
				t.Fatal(err)
			}
			endLease(u.ID)
		}
		h := newHarness(t)
		b := &flakyBus{Bus: h.a.svc.Bus}
		h.a.svc.Bus, h.a.users = b, users
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() { h.a.drainOutbox(ctx) })
		}
		wg.Wait()
		seen := map[string]int{}
		for _, id := range b.created(t) {
			seen[id]++
		}
		if len(seen) != n || len(b.sent) != n {
			t.Fatalf("%d events for %d users, want %d for %d", len(b.sent), len(seen), n, n)
		}
	})
}

// TestOwedEventIsOnlyAnExtraField: the stored user is the document v1.0
// wrote plus the note, and is exactly that document once it is announced.
func TestOwedEventIsOnlyAnExtraField(t *testing.T) {
	m := realMongoUsers(t)
	ctx := context.Background()
	u, _, err := m.FindOrCreate(ctx, ChannelEmail, "dave@example.com", "user")
	if err != nil {
		t.Fatal(err)
	}
	fields := func() map[string]bool {
		var d bson.M
		if err := m.c.FindOne(ctx, bson.M{"_id": u.ID}).Decode(&d); err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for k := range d {
			out[k] = true
		}
		return out
	}
	if f := fields(); len(f) != 5 || !f["_id"] || !f["email"] || !f["role"] || !f["created_at"] || !f[fieldEventDue] {
		t.Errorf("fields of a new user = %v", f)
	}
	if err := m.MarkAnnounced(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if f := fields(); len(f) != 4 || f[fieldEventDue] {
		t.Errorf("fields of an announced user = %v", f)
	}
}

// TestOutboxStopsWithTheService: the drain runs at start and shutdown waits
// for it.
func TestOutboxStopsWithTheService(t *testing.T) {
	env := map[string]string{"APP_ENV": "test"}
	s, err := service.New("auth", service.WithGetenv(func(k string) string { return env[k] }), service.WithRegistry(obs.NewRegistry()))
	if err != nil {
		t.Fatal(err)
	}
	a, err := build(s, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := &flakyBus{Bus: s.Bus}
	s.Bus = b
	users := a.users.(*MemoryUsers)
	u, _, _ := users.FindOrCreate(context.Background(), ChannelEmail, "erin@example.com", "user")
	users.due[u.ID] = time.Now().Add(-time.Second)
	a.startOutbox(s)
	for deadline := time.Now().Add(3 * time.Second); len(b.created(t)) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the outbox was not drained at start")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}
