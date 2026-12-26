package main

import (
	"context"
	"errors"
	"maps"
	"os"
	"testing"
	"time"

	weftmongo "github.com/omarmaarouf18/weft/drivers/mongo"
	"github.com/omarmaarouf18/weft/kit/testutil"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// stores returns every Store implementation to run the contract against:
// the in-memory double always, MongoDB when TEST_MONGO_URI is set (CI).
// Each factory takes the subtest's t, so a failure is reported (and stops)
// the subtest that hit it.
func stores(t *testing.T) map[string]func(t *testing.T) Store {
	out := map[string]func(t *testing.T) Store{"memory": func(*testing.T) Store { return newMemStore() }}
	uri := os.Getenv("TEST_MONGO_URI")
	if uri == "" {
		t.Log("TEST_MONGO_URI unset: MongoStore not exercised here (CI runs it)")
		return out
	}
	out["mongo"] = func(t *testing.T) Store {
		ctx := context.Background()
		// MongoDB database names cannot contain '.', spaces and a few other
		// characters; testutil.ID yields [A-Za-z0-9_-] only, unique per run.
		db := testutil.ID("chat_test")
		client, database, err := weftmongo.Connect(ctx, uri, db)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = database.Drop(ctx); _ = client.Disconnect(ctx) })
		s, err := NewMongoStore(ctx, database)
		if err != nil {
			t.Fatal(err)
		}
		// An agent with a digest token and a legacy plaintext one.
		_, _ = database.Collection("support_agents").InsertMany(ctx, []any{
			bson.M{"_id": "agent-1", "status": "available", "token": hashToken(agentTok)},
			bson.M{"_id": "legacy", "status": "available", "token": "plain-legacy-token"},
		})
		return s
	}
	return out
}

func TestStoreContract(t *testing.T) {
	for name, mk := range stores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := mk(t)
			if m, ok := s.(*memStore); ok {
				m.addAgent("agent-1", agentTok)
			}

			for i, text := range []string{"one", "two", "three"} {
				ts := time.Now().UTC().Add(time.Duration(i) * time.Millisecond)
				if err := s.SaveMessage(ctx, &Message{Channel: "job:1", Content: text, Type: "message", CreatedAt: &ts}); err != nil {
					t.Fatal(err)
				}
			}
			h, err := s.History(ctx, "job:1", 2)
			if err != nil || len(h) != 2 || h[0].Content != "two" || h[1].Content != "three" || h[0].ID == "" {
				t.Fatalf("history (newest two, oldest first): %+v %v", h, err)
			}

			if a, err := s.AgentByToken(ctx, agentTok); err != nil || a.ID != "agent-1" {
				t.Fatalf("agent by token: %v %v", a, err)
			}
			if _, err := s.AgentByToken(ctx, "unknown"); !errors.Is(err, errNotFound) {
				t.Fatalf("unknown agent: %v", err)
			}

			tk, err := s.CreateTicket(ctx, "cust", "job:1")
			if err != nil || tk.Status != StatusPending || tk.ID == "" {
				t.Fatalf("create: %+v %v", tk, err)
			}
			if _, err := s.Ticket(ctx, "tkt-missing"); !errors.Is(err, errNotFound) {
				t.Fatalf("missing ticket: %v", err)
			}
			if _, err := s.ResolveTicket(ctx, "tkt-missing", "n", "r", false); !errors.Is(err, errNotFound) {
				t.Fatalf("resolve missing: %v", err)
			}
			acc, err := s.AcceptTicket(ctx, tk.ID, "rev")
			if err != nil || acc.Status != StatusAssigned || acc.AssignedReviewer != "rev" {
				t.Fatalf("accept: %+v %v", acc, err)
			}
			if _, err := s.AcceptTicket(ctx, tk.ID, "rev2"); !errors.Is(err, errNotPending) {
				t.Fatalf("second accept: %v", err)
			}
			open, assigned, err := s.TicketCounts(ctx)
			if err != nil || open != 0 || assigned != 1 {
				t.Fatalf("counts: %d %d %v", open, assigned, err)
			}
			if _, err := s.ResolveTicket(ctx, tk.ID, "mine now", "rev2", true); !errors.Is(err, errNotOwn) {
				t.Fatalf("resolve of another reviewer's ticket: %v", err)
			}
			if _, _, err := s.TransferTicket(ctx, "tkt-missing", "rev2"); !errors.Is(err, errNotFound) {
				t.Fatalf("transfer missing: %v", err)
			}
			if _, _, err := s.TransferTicket(ctx, tk.ID, "rev"); !errors.Is(err, errSameOwner) {
				t.Fatalf("transfer to its assignee: %v", err)
			}
			for _, step := range [][2]string{{"rev", "rev2"}, {"rev2", "rev"}} {
				moved, previous, err := s.TransferTicket(ctx, tk.ID, step[1])
				if err != nil || previous != step[0] || moved.AssignedReviewer != step[1] || moved.Status != StatusAssigned {
					t.Fatalf("transfer %v: %+v from %q, %v", step, moved, previous, err)
				}
				if stored, err := s.Ticket(ctx, tk.ID); err != nil || stored.AssignedReviewer != step[1] || stored.AssignedAgentID != step[1] {
					t.Fatalf("stored after transfer %v: %+v %v", step, stored, err)
				}
			}
			res, err := s.ResolveTicket(ctx, tk.ID, "done", "rev", true)
			if err != nil || res.Status != StatusResolved || res.ResolutionNote != "done" || res.ResolvedAt == nil {
				t.Fatalf("resolve: %+v %v", res, err)
			}
			if _, err := s.ResolveTicket(ctx, tk.ID, "again", "rev", true); !errors.Is(err, errAlreadyDone) {
				t.Fatalf("second resolve: %v", err)
			}
			if _, _, err := s.TransferTicket(ctx, tk.ID, "rev2"); !errors.Is(err, errAlreadyDone) {
				t.Fatalf("transfer after resolve: %v", err)
			}

			for i := 0; i < 3; i++ {
				if _, err := s.CreateTicket(ctx, "other", ""); err != nil {
					t.Fatal(err)
				}
			}
			mine, total, err := s.CustomerTickets(ctx, "other", Page{Page: 2, Limit: 2})
			if err != nil || total != 3 || len(mine) != 1 {
				t.Fatalf("customer page 2: %d items, total %d, %v", len(mine), total, err)
			}
			pending, total, err := s.ListTickets(ctx, StatusPending, "", Page{})
			if err != nil || total != 3 || len(pending) != 3 {
				t.Fatalf("pending list: %d %v", total, err)
			}

			for _, a := range []string{"ticket.accept", "ticket.resolve"} {
				if err := s.AppendAudit(ctx, &AuditRecord{ID: newID(""), ActorID: "rev", Action: a, TargetID: tk.ID, CreatedAt: time.Now().UTC()}); err != nil {
					t.Fatal(err)
				}
			}
			recs, total, err := s.ListAudit(ctx, AuditFilter{Action: "ticket.resolve"}, 10)
			if err != nil || total != 1 || len(recs) != 1 {
				t.Fatalf("audit filter: %d %v", total, err)
			}
			if err := s.AppendAudit(ctx, &AuditRecord{ID: newID(""), ActorID: "rev3", Action: "ticket.accept", CreatedAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			for _, c := range []struct {
				actors []string
				want   int64
			}{{nil, 3}, {[]string{"rev"}, 2}, {[]string{"rev", "rev3"}, 3}, {[]string{"nobody"}, 0}} {
				if _, total, err := s.ListAudit(ctx, AuditFilter{ActorIDs: c.actors}, 10); err != nil || total != c.want {
					t.Fatalf("audit of %v: %d, want %d, %v", c.actors, total, c.want, err)
				}
			}
		})
	}
}

func TestTicketTrends(t *testing.T) {
	mk := stores(t)["mongo"]
	if mk == nil {
		t.Skip("needs TEST_MONGO_URI")
	}
	ctx := context.Background()
	s := mk(t).(*MongoStore)
	now := time.Now().UTC().Truncate(time.Millisecond)

	empty, err := s.TicketTrends(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"tickets_7d": 0, "tickets_prev_7d": 0, "resolved_7d": 0, "resolved_prev_7d": 0}
	if !maps.Equal(empty, want) {
		t.Fatalf("without tickets: %v, want %v", empty, want)
	}

	ago := func(d time.Duration) *time.Time { ts := now.Add(-d); return &ts }
	const day = 24 * time.Hour
	docs := []any{
		Ticket{ID: "a", Status: StatusResolved, CreatedAt: *ago(2 * day), ResolvedAt: ago(2*day - time.Hour)},
		Ticket{ID: "b", Status: StatusResolved, CreatedAt: *ago(3 * day), ResolvedAt: ago(3*day - 3*time.Hour)},
		Ticket{ID: "c", Status: StatusResolved, CreatedAt: *ago(9 * day), ResolvedAt: ago(9*day - 30*time.Minute)},
		Ticket{ID: "d", Status: StatusPending, CreatedAt: *ago(5 * time.Hour)},
		Ticket{ID: "e", Status: StatusPending, CreatedAt: *ago(time.Hour)},
		Ticket{ID: "f", Status: StatusAssigned, CreatedAt: *ago(20 * day)},
	}
	if _, err := s.tickets.InsertMany(ctx, docs); err != nil {
		t.Fatal(err)
	}
	got, err := s.TicketTrends(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	want = map[string]int64{
		"tickets_7d": 4, "tickets_prev_7d": 1,
		"resolved_7d": 2, "resolved_prev_7d": 1,
		"resolve_minutes_7d": 120, "resolve_minutes_prev_7d": 30,
		"oldest_waiting_minutes": 300,
	}
	if !maps.Equal(got, want) {
		t.Fatalf("trends: %v, want %v", got, want)
	}
}
