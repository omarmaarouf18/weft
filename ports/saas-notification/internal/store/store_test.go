package store

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	weftmongo "github.com/omarmaarouf18/weft/drivers/mongo"
	"github.com/omarmaarouf18/weft/kit/testutil"
)

// stores returns every Store implementation to run the contract against: the in-memory twin always,
// MongoDB when TEST_MONGO_URI is set (CI).
func stores(t *testing.T) map[string]func(t *testing.T) Store {
	out := map[string]func(t *testing.T) Store{"memory": func(*testing.T) Store { return NewMemory() }}
	uri := os.Getenv("TEST_MONGO_URI")
	if uri == "" {
		t.Log("TEST_MONGO_URI unset: the MongoDB store is not exercised here (CI runs it)")
		return out
	}
	out["mongo"] = func(t *testing.T) Store {
		ctx := context.Background()
		client, db, err := weftmongo.Connect(ctx, uri, testutil.ID("notif_test"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Drop(ctx); _ = client.Disconnect(ctx) })
		s, err := NewMongoDB(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	return out
}

func ids(ns []Notification) []string {
	out := make([]string, 0, len(ns))
	for _, n := range ns {
		out = append(out, n.ID)
	}
	return out
}

func eq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestStoreContract(t *testing.T) {
	for name, mk := range stores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := mk(t)
			base := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Hour)
			at := func(i int) time.Time { return base.Add(time.Duration(i) * time.Minute) }
			add := func(n Notification) {
				t.Helper()
				if err := s.InsertNotification(ctx, &n); err != nil {
					t.Fatal(err)
				}
			}
			add(Notification{ID: "direct", Type: "popup", TenantID: "t1", UserID: "alice", Title: "d", Body: "b", Timestamp: at(1)})
			add(Notification{ID: "direct-other-tenant", Type: "popup", TenantID: "t2", UserID: "alice", Title: "d", Body: "b", Timestamp: at(2)})
			add(Notification{ID: "multi", Type: "popup", TenantID: "t1", UserIDs: []string{"alice", "bob"}, Title: "d", Body: "b", Timestamp: at(3)})
			add(Notification{ID: "tenant", Type: "popup", TenantID: "t1", Title: "d", Body: "b", Timestamp: at(4)})
			add(Notification{ID: "owners", Type: "popup", TenantID: "t1", Roles: []string{"owner"}, Title: "d", Body: "b", Timestamp: at(5)})
			add(Notification{ID: "global", Type: "popup", Global: true, Title: "d", Body: "b", Timestamp: at(6)})
			add(Notification{ID: "job", Type: "job_alert", TenantID: "t1", UserID: "bob", JobID: "j9", Title: "d", Body: "b", Timestamp: at(7),
				Params: map[string]string{"service_name": "x"}})

			// Recipient-first scoping: an explicit recipient receives it whatever the tenant;
			// tenant and role only scope broadcasts.
			got, err := s.ListForUser(ctx, "t1", "alice", []string{"client"}, 30, nil)
			if err != nil || !eq(ids(got), []string{"global", "tenant", "multi", "direct-other-tenant", "direct"}) {
				t.Fatalf("alice (client): %v %v", ids(got), err)
			}
			got, _ = s.ListForUser(ctx, "t1", "carol", []string{"owner"}, 30, nil)
			if !eq(ids(got), []string{"global", "owners", "tenant"}) {
				t.Fatalf("carol (owner): %v", ids(got))
			}
			got, _ = s.ListForUser(ctx, "t2", "dave", []string{"client"}, 30, nil)
			if !eq(ids(got), []string{"global"}) {
				t.Fatalf("dave in another tenant sees only the global one: %v", ids(got))
			}

			// Paging.
			before := at(4)
			got, _ = s.ListForUser(ctx, "t1", "alice", []string{"client"}, 2, &before)
			if !eq(ids(got), []string{"multi", "direct-other-tenant"}) {
				t.Fatalf("page: %v", ids(got))
			}

			// Read state is per user.
			if err := s.MarkRead(ctx, "t1", "alice", []string{"client"}, "tenant"); err != nil {
				t.Fatal(err)
			}
			if err := s.MarkRead(ctx, "t1", "alice", []string{"client"}, "nope"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("missing id: %v", err)
			}
			if err := s.MarkRead(ctx, "t1", "alice", []string{"client"}, "job"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("another user's notification must be not found: %v", err)
			}
			got, _ = s.ListForUser(ctx, "t1", "alice", []string{"client"}, 30, nil)
			read := map[string]bool{}
			for _, n := range got {
				read[n.ID] = n.IsRead
			}
			if !read["tenant"] || read["global"] {
				t.Fatalf("alice read state: %v", read)
			}
			got, _ = s.ListForUser(ctx, "t1", "erin", []string{"client"}, 30, nil)
			for _, n := range got {
				if n.IsRead {
					t.Fatalf("erin must not see alice's read marks: %s", n.ID)
				}
			}
			if err := s.MarkAllRead(ctx, "t1", "alice", []string{"client"}); err != nil {
				t.Fatal(err)
			}
			got, _ = s.ListForUser(ctx, "t1", "alice", []string{"client"}, 30, nil)
			for _, n := range got {
				if !n.IsRead {
					t.Fatalf("read-all left %s unread", n.ID)
				}
			}

			// Delete: exclusive recipient is removed, shared ones are dismissed for the caller only.
			if err := s.Delete(ctx, "t1", "alice", []string{"client"}, "direct"); err != nil {
				t.Fatal(err)
			}
			if err := s.Delete(ctx, "t1", "alice", []string{"client"}, "tenant"); err != nil {
				t.Fatal(err)
			}
			if err := s.Delete(ctx, "t1", "alice", []string{"client"}, "direct"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("second delete: %v", err)
			}
			got, _ = s.ListForUser(ctx, "t1", "alice", []string{"client"}, 30, nil)
			if !eq(ids(got), []string{"global", "multi", "direct-other-tenant"}) {
				t.Fatalf("after delete: %v", ids(got))
			}
			got, _ = s.ListForUser(ctx, "t1", "erin", []string{"client"}, 30, nil)
			if !eq(ids(got), []string{"global", "tenant"}) {
				t.Fatalf("erin still sees the tenant broadcast: %v", ids(got))
			}
			if err := s.DeleteAll(ctx, "t1", "alice", []string{"client"}); err != nil {
				t.Fatal(err)
			}
			got, _ = s.ListForUser(ctx, "t1", "alice", []string{"client"}, 30, nil)
			if len(got) != 0 {
				t.Fatalf("after delete-all: %v", ids(got))
			}
			got, _ = s.ListForUser(ctx, "t1", "bob", []string{"client"}, 30, nil)
			if !eq(ids(got), []string{"job", "global", "tenant", "multi"}) {
				t.Fatalf("bob keeps his notifications: %v", ids(got))
			}

			// By job, with the params round trip.
			byJob, err := s.ListByJobID(ctx, "j9", 50)
			if err != nil || len(byJob) != 1 || byJob[0].Params["service_name"] != "x" {
				t.Fatalf("by job: %+v %v", byJob, err)
			}
			if none, _ := s.ListByJobID(ctx, "", 50); len(none) != 0 {
				t.Fatalf("empty job id: %v", none)
			}
		})
	}
}

func TestAdminSendsAndAuditContract(t *testing.T) {
	for name, mk := range stores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := mk(t)
			now := time.Now().UTC().Truncate(time.Millisecond)
			for i, key := range []string{"k1", "", "k3"} {
				err := s.CreateAdminNotificationSend(ctx, &AdminNotificationSend{ID: "send-" + string(rune('a'+i)), IdempotencyKey: key,
					ReviewerID: "r1", Status: SendStatusQueued, CreatedAt: now.Add(time.Duration(i) * time.Second)})
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := s.CreateAdminNotificationSend(ctx, &AdminNotificationSend{ID: "send-z", IdempotencyKey: "k1", CreatedAt: now}); err == nil {
				t.Fatal("a second job with the same idempotency key must be refused")
			}
			if got, err := s.GetAdminNotificationSendByIdempotencyKey(ctx, "k3"); err != nil || got == nil || got.ID != "send-c" {
				t.Fatalf("by key: %+v %v", got, err)
			}
			if got, err := s.GetAdminNotificationSendByIdempotencyKey(ctx, "unknown"); err != nil || got != nil {
				t.Fatalf("unknown key: %+v %v", got, err)
			}
			if _, err := s.GetAdminNotificationSendByID(ctx, "missing"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("missing job: %v", err)
			}
			if err := s.UpdateAdminNotificationSendProgress(ctx, "send-a", SendStatusDone, 4, 1, ""); err != nil {
				t.Fatal(err)
			}
			a, _ := s.GetAdminNotificationSendByID(ctx, "send-a")
			if a.Status != SendStatusDone || a.SentCount != 4 || a.FailedCount != 1 || a.CompletedAt == nil {
				t.Fatalf("progress: %+v", a)
			}
			list, total, err := s.ListAdminNotificationSends(ctx, 1, 2)
			if err != nil || total != 3 || len(list) != 2 || list[0].ID != "send-c" {
				t.Fatalf("list: %v %d %v", list, total, err)
			}

			for i, act := range []string{"notification.send", "other"} {
				if err := s.AppendAdminAudit(ctx, &AdminAuditRecord{ID: "a" + string(rune('0'+i)), Source: "notification-service", ActorID: "r1",
					Action: act, TargetType: "x", TargetID: "send-a", RequestID: "req", CreatedAt: now.Add(time.Duration(i) * time.Second)}); err != nil {
					t.Fatal(err)
				}
			}
			recs, total64, err := s.ListAdminAudit(ctx, AdminAuditFilter{Action: "notification.send"}, 10)
			if err != nil || total64 != 1 || len(recs) != 1 || recs[0].ID != "a0" {
				t.Fatalf("audit filter: %v %d %v", recs, total64, err)
			}
			recs, total64, _ = s.ListAdminAudit(ctx, AdminAuditFilter{ActorID: "r1"}, 1)
			if total64 != 2 || len(recs) != 1 || recs[0].ID != "a1" {
				t.Fatalf("audit newest first and limited: %v %d", recs, total64)
			}
		})
	}
}

// ListUnreadSince is the query behind a stream that resumes.
func TestListUnreadSinceContract(t *testing.T) {
	for name, mk := range stores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := mk(t)
			since := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
			at := func(i int) time.Time { return since.Add(time.Duration(i) * time.Second) }
			for _, n := range []Notification{
				{ID: "before", UserID: "cust", Timestamp: at(-1)},
				{ID: "at-since", UserID: "cust", Timestamp: since},
				{ID: "other-tenant", UserID: "cust", TenantID: "t-owner", Roles: []string{"client"}, Timestamp: at(1)},
				{ID: "someone-else", UserID: "other", TenantID: "t-cust", Timestamp: at(2)},
				{ID: "other-role", TenantID: "t-cust", Roles: []string{"owner"}, Timestamp: at(3)},
				{ID: "read", UserID: "cust", ReadBy: []string{"cust"}, Timestamp: at(4)},
				{ID: "dismissed", Global: true, DismissedBy: []string{"cust"}, Timestamp: at(5)},
				{ID: "read-by-other", Global: true, ReadBy: []string{"other"}, Timestamp: at(6)},
				{ID: "tenant-wide", TenantID: "t-cust", Timestamp: at(7)},
			} {
				if err := s.InsertNotification(ctx, &n); err != nil {
					t.Fatal(err)
				}
			}
			for limit, want := range map[int][]string{
				0: {"at-since", "other-tenant", "read-by-other", "tenant-wide"},
				2: {"read-by-other", "tenant-wide"},
			} {
				got, err := s.ListUnreadSince(ctx, "t-cust", "cust", []string{"client"}, since, limit)
				if err != nil || !eq(ids(got), want) {
					t.Errorf("limit %d: got %v %v, want %v", limit, ids(got), err, want)
				}
			}
		})
	}
}

func TestEraseAccountDataContract(t *testing.T) {
	for name, mk := range stores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := mk(t)
			at := time.Now().UTC().Truncate(time.Millisecond)
			for _, n := range []Notification{
				{ID: "direct", TenantID: "t1", UserID: "gone"},
				{ID: "all-gone", TenantID: "t1", UserIDs: []string{"gone", "staff"}},
				{ID: "shared", TenantID: "t1", UserIDs: []string{"gone", "stays"}, ReadBy: []string{"gone", "stays"}, DismissedBy: []string{"gone"}},
				{ID: "other", TenantID: "t1", UserID: "stays"},
				{ID: "broadcast", TenantID: "t1", ReadBy: []string{"gone"}},
			} {
				n.Timestamp = at
				if err := s.InsertNotification(ctx, &n); err != nil {
					t.Fatal(err)
				}
			}
			for id, aud := range map[string]AdminAudience{
				"by-id":    {Kind: "user", UserID: "gone", Email: "Gone@example.com"},
				"by-email": {Kind: "user", Email: "gone@example.com"},
				"by-phone": {Kind: "user", Phone: "+201"},
				"another":  {Kind: "user", Email: "stays@example.com", Phone: "+202"},
			} {
				if err := s.CreateAdminNotificationSend(ctx, &AdminNotificationSend{ID: id, IdempotencyKey: id, Audience: aud}); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 { // repeating is safe
				if err := s.EraseAccountData(ctx, []string{"gone", "staff"}, []string{"gone@example.com", "+201"}); err != nil {
					t.Fatal(err)
				}
				// "all-gone" must not turn into a broadcast to the tenant.
				for user, want := range map[string]int{"gone": 1, "stranger": 1, "stays": 3} {
					if got, err := s.ListForUser(ctx, "t1", user, nil, 30, nil); err != nil || len(got) != want {
						t.Errorf("%s sees %v (%v), want %d", user, ids(got), err, want)
					}
				}
				for id, want := range map[string]AdminAudience{
					"by-id": {Kind: "user", UserID: "gone"}, "by-email": {Kind: "user"}, "by-phone": {Kind: "user"},
					"another": {Kind: "user", Email: "stays@example.com", Phone: "+202"},
				} {
					if got, err := s.GetAdminNotificationSendByID(ctx, id); err != nil || got.Audience != want {
						t.Errorf("send %s: %+v %v, want %+v", id, got, err, want)
					}
				}
			}
			got, _ := s.ListForUser(ctx, "t1", "stays", nil, 30, nil)
			for _, n := range got {
				if n.ID == "shared" && (!eq(n.UserIDs, []string{"stays"}) || !eq(n.ReadBy, []string{"stays"}) || len(n.DismissedBy) != 0) {
					t.Errorf("shared notification keeps the erased user: %+v", n)
				}
			}
			// Without contacts nothing but the ids counts.
			if err := s.EraseAccountData(ctx, []string{"nobody"}, nil); err != nil {
				t.Fatal(err)
			}
			if got, _ := s.GetAdminNotificationSendByID(ctx, "another"); got.Audience.Phone != "+202" {
				t.Errorf("an unrelated erase changed another send: %+v", got.Audience)
			}
		})
	}
}
