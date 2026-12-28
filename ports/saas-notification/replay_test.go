package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/ports/saas-notification/internal/store"
)

func TestEventCursorRoundTrip(t *testing.T) {
	at := time.Date(2026, 12, 25, 10, 0, 0, 123_456_789, time.UTC)
	for _, id := range []string{"", "notif-1", "notif-1-user.with.dots"} {
		got, ok := parseEventCursor(eventCursor{at: at, id: id}.String())
		if want := at.Truncate(time.Millisecond); !ok || !got.at.Equal(want) || got.id != id {
			t.Errorf("id %q: got %+v %v, want at=%v", id, got, ok, want)
		}
	}
	for _, s := range []string{"", " ", "notif-123", "0", "-5.notif-1", ".notif-1", "99999999999999999999.x"} {
		if c, ok := parseEventCursor(s); ok {
			t.Errorf("parseEventCursor(%q) = %+v, want refused", s, c)
		}
	}
}

func TestFormatEventCannotBeSplit(t *testing.T) {
	event, err := formatEvent(Notification{ID: "notif-1\n\nevent: forged", Title: "line\nbreak", Timestamp: time.UnixMilli(1700000000000)})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(event), "\n"); got != 4 {
		t.Errorf("want exactly 3 fields and the blank line, got %q", event)
	}
	if got := eventNotificationID(event); got != "notif-1event: forged" {
		t.Errorf("eventNotificationID = %q", got)
	}
	if got := eventNotificationID([]byte("event: connected\ndata: {}\n\n")); got != "" {
		t.Errorf("event without id: %q, want empty", got)
	}
}

// replayStore lets a test act inside the replay query.
type replayStore struct {
	*store.Memory
	onList func() error
}

func (s *replayStore) ListUnreadSince(ctx context.Context, tenantID, userID string, roles []string, since time.Time, limit int) ([]store.Notification, error) {
	if s.onList != nil {
		if err := s.onList(); err != nil {
			return nil, err
		}
	}
	return s.Memory.ListUnreadSince(ctx, tenantID, userID, roles, since, limit)
}

type replayEnv struct {
	*env
	st  *replayStore
	tok string
}

// newReplayEnv has one user, "cust" (client role, tenant "t-cust").
func newReplayEnv(t *testing.T) *replayEnv {
	st := &replayStore{Memory: store.NewMemory()}
	e := newEnvStore(t, nil, nil, st)
	return &replayEnv{env: e, st: st, tok: e.addUser("cust", "t-cust", "user")}
}

// connect opens the stream, checks the connected event and returns its id.
func (e *replayEnv) connect(lastEventID string) (*sse, string) {
	e.t.Helper()
	s := e.streamFrom(e.srv.URL, e.tok, lastEventID)
	if name, _ := s.next(e.t); name != "connected" {
		e.t.Fatalf("first event = %s, want connected", name)
	}
	return s, <-s.ids
}

func (e *replayEnv) persist(items ...store.Notification) {
	e.t.Helper()
	for i := range items {
		if err := e.st.InsertNotification(context.Background(), &items[i]); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *replayEnv) send(title string) {
	e.t.Helper()
	if code, out := e.do("POST", "/notifications/send", map[string]any{"tenant_id": "t-cust", "user_id": "cust", "title": title, "body": "b"}); code != 200 {
		e.t.Fatalf("send = %d %v", code, out)
	}
}

// expect reads the next notifications by title and returns the last SSE id.
func (e *replayEnv) expect(s *sse, titles ...string) (id string) {
	e.t.Helper()
	for _, want := range titles {
		if _, data := s.next(e.t); data["title"] != want {
			e.t.Fatalf("next notification = %v, want %q", data, want)
		}
		id = <-s.ids
	}
	return id
}

func gap(title string, at time.Time) store.Notification {
	return store.Notification{ID: "id-" + title, Type: "popup", UserID: "cust", Title: title, Body: "b", Timestamp: at}
}

// A client that drops and returns with its last id gets the gap, oldest
// first, then the live events.
func TestStreamReplaysTheGap(t *testing.T) {
	e := newReplayEnv(t)
	s, _ := e.connect("")
	e.send("seen")
	last := e.expect(s, "seen")
	_ = s.resp.Body.Close()

	e.persist(gap("gap-1", time.Now().Add(10*time.Millisecond)), gap("gap-2", time.Now().Add(20*time.Millisecond)))
	s, id := e.connect(last)
	if id != "" {
		t.Errorf("a resuming stream must not move the cursor before the replay, got id %q", id)
	}
	e.expect(s, "gap-1", "gap-2")
	e.send("live")
	e.expect(s, "live")
}

// The connected event already carries a cursor, so a client that dropped
// before any notification can resume too. Without a cursor of ours there is
// no replay: the history covers a cold start.
func TestStreamStartsWithACursor(t *testing.T) {
	for _, header := range []string{"", "not-a-cursor"} {
		t.Run(fmt.Sprintf("header=%q", header), func(t *testing.T) {
			e := newReplayEnv(t)
			e.persist(gap("old", time.Now().Add(-time.Hour)))
			s, id := e.connect(header)
			_ = s.resp.Body.Close()
			e.persist(gap("gap", time.Now().Add(10*time.Millisecond)))
			s, _ = e.connect(id)
			e.expect(s, "gap")
			s.none(t)
		})
	}
}

// Replay follows the scoping of the history, and the cursor holds although
// its own notification was deleted.
func TestStreamReplayScope(t *testing.T) {
	e := newReplayEnv(t)
	base := time.Now().Add(-time.Minute).UTC()
	at := func(i int) time.Time { return base.Add(time.Duration(i) * time.Second) }
	read := gap("already-read", at(5))
	read.ReadBy = []string{"cust"}
	e.persist(gap("before-cursor", at(-1)), gap("same-ms", base),
		store.Notification{ID: "other-user", UserID: "other", TenantID: "t-cust", Title: "other-user", Timestamp: at(2)},
		store.Notification{ID: "other-tenant", TenantID: "t-owner", Title: "other-tenant", Timestamp: at(3)},
		store.Notification{ID: "other-role", TenantID: "t-cust", Roles: []string{"owner"}, Title: "other-role", Timestamp: at(4)},
		read,
		store.Notification{ID: "global", Global: true, Title: "global", Timestamp: at(7)})
	s, _ := e.connect(eventCursor{at: base, id: "deleted"}.String())
	e.expect(s, "same-ms", "global")
	s.none(t)
}

// A notification sent while the replay query runs is both in the store and in
// the live queue; the client gets it once.
func TestStreamReplayDoesNotDuplicateLive(t *testing.T) {
	e := newReplayEnv(t)
	e.st.onList = func() error { e.send("racing"); return nil }
	s, _ := e.connect(eventCursor{at: time.Now().Add(-time.Second)}.String())
	e.expect(s, "racing")
	e.send("live")
	e.expect(s, "live")
}

func TestStreamReplayFailureKeepsLiveDelivery(t *testing.T) {
	e := newReplayEnv(t)
	e.persist(gap("gap", time.Now()))
	e.st.onList = func() error { return errors.New("mongo is down") }
	s, _ := e.connect(eventCursor{at: time.Now().Add(-time.Second)}.String())
	e.send("live")
	e.expect(s, "live")
}

func TestStreamReplayIsCappedToTheNewest(t *testing.T) {
	e := newReplayEnv(t)
	base := time.Now().Add(-time.Hour).UTC()
	var want []string
	for i := range maxReplayed + 5 {
		title := fmt.Sprintf("n-%03d", i)
		e.persist(gap(title, base.Add(time.Duration(i)*time.Second)))
		want = append(want, title)
	}
	s, _ := e.connect(eventCursor{at: base}.String())
	e.expect(s, want[5:]...)
}

// A stream never ends by itself, so the shutdown ends it instead of waiting
// for it until its timeout.
func TestShutdownEndsStreams(t *testing.T) {
	e := newEnvWith(t, map[string]string{"HTTP_ADDR": "127.0.0.1:0"})
	if err := e.svc.Start(); err != nil {
		t.Fatal(err)
	}
	s := e.streamFrom("http://"+e.svc.Addr(), e.addUser("ann", "t1", "user"), "")
	s.next(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := e.svc.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown = %v", err)
	}
	s.closed(t)
	// A stream that arrives at a closed hub ends at once.
	late := e.stream(e.addUser("bob", "t1", "user"))
	late.next(t)
	late.closed(t)
}

// auth-service counts failed reviewer checks per browser address, so the
// address the console reports travels with the check. The caller's own
// X-Forwarded-For does not.
func TestReviewerCheckCarriesTheConsoleClientIP(t *testing.T) {
	e := newEnv(t)
	for _, tc := range []struct{ header, want string }{{"X-Console-Client-IP", "203.0.113.10"}, {"X-Forwarded-For", ""}} {
		if code, out := e.do("GET", "/admin/notifications/sends", nil, "X-Reviewer-Token", reviewerTok, tc.header, "203.0.113.10"); code != 200 {
			t.Fatalf("sends = %d %v", code, out)
		}
		e.auth.mu.Lock()
		got := e.auth.reviewerIPs[len(e.auth.reviewerIPs)-1]
		e.auth.mu.Unlock()
		if got != tc.want {
			t.Errorf("%s: auth-service got %q, want %q", tc.header, got, tc.want)
		}
	}
}
