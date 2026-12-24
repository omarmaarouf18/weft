package ws

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/pubsub"
)

// Connections are found through the per-user and per-session sets, so these
// must follow every connect and every way to disconnect.
func TestUserAndSessionIndexes(t *testing.T) {
	ps := pubsub.NewMemory(pubsub.MemoryOptions{})
	h := NewHub(Options{PubSub: ps})
	defer h.Close()
	srv := serve(t, h) // the session of user u is "sid-u"

	dial(t, srv, "alice", nil)
	dial(t, srv, "alice", nil)
	bob := dial(t, srv, "bob", nil)
	carol := dial(t, srv, "carol", nil)
	dial(t, srv, "dave", nil)
	waitConns(t, h, 5)

	h.DisconnectUser("alice", "another-session")
	h.DisconnectUser("nobody", "")
	time.Sleep(50 * time.Millisecond)
	waitConns(t, h, 5)

	h.DisconnectUser("alice", "sid-alice") // both connections of one session
	waitConns(t, h, 3)
	_ = bob.Close() // the client goes away
	waitConns(t, h, 2)
	time.Sleep(100 * time.Millisecond) // let the subscription settle
	if err := ps.Publish(context.Background(), "account:events", []byte(`{"action":"SESSION_REVOKED","sid":"sid-carol"}`)); err != nil {
		t.Fatal(err)
	}
	waitConns(t, h, 1)
	_ = carol.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := carol.ReadMessage(); err == nil {
		t.Fatal("carol's session was revoked: she should have been disconnected")
	}

	h.mu.RLock()
	if len(h.users) != 1 || len(h.users["dave"]) != 1 || len(h.sessions) != 1 || len(h.sessions["sid-dave"]) != 1 {
		t.Errorf("only dave is left, but users = %v, sessions = %v", h.users, h.sessions)
	}
	h.mu.RUnlock()

	h.DisconnectUser("dave", "")
	waitConns(t, h, 0)
	h.mu.RLock()
	defer h.mu.RUnlock()
	if len(h.users)+len(h.sessions)+len(h.rooms) != 0 {
		t.Errorf("sets left behind: users = %v, sessions = %v, rooms = %v", h.users, h.sessions, h.rooms)
	}
}

// Disconnecting one user must not cost more with more connections.
func BenchmarkDisconnectUser(b *testing.B) {
	for _, n := range []int{1000, 50000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			h := NewHub(Options{})
			for i := range n {
				id := Identity{UserID: fmt.Sprint("user-", i), SID: fmt.Sprint("sid-", i)}
				c := &Conn{Identity: id, key: id, hub: h}
				h.conns[c] = struct{}{}
				file(h.users, id.UserID, c)
				file(h.sessions, id.SID, c)
			}
			for b.Loop() {
				h.DisconnectUser("user-5", "another-session")
			}
		})
	}
}
