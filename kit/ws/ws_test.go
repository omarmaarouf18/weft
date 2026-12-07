package ws

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/omarmaarouf18/weft/kit/pubsub"
)

func serve(t *testing.T, h *Hub) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid := r.URL.Query().Get("u")
		_ = h.Serve(w, r, Identity{UserID: uid, SID: "sid-" + uid}, func(c *Conn, msg []byte) {
			if strings.HasPrefix(string(msg), "join:") {
				c.Join(strings.TrimPrefix(string(msg), "join:"))
				c.Send([]byte("joined"))
			}
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func dial(t *testing.T, srv *httptest.Server, user string, hdr http.Header) *websocket.Conn {
	t.Helper()
	u := "ws" + strings.TrimPrefix(srv.URL, "http") + "/?u=" + user
	c, _, err := websocket.DefaultDialer.Dial(u, hdr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func read(t *testing.T, c *websocket.Conn) string {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, b, err := c.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return string(b)
}

func waitConns(t *testing.T, h *Hub, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for h.Count() != n && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if h.Count() != n {
		t.Fatalf("connections = %d, want %d", h.Count(), n)
	}
}

func TestCrossInstanceRoomsUsersAndRevocation(t *testing.T) {
	ps := pubsub.NewMemory(pubsub.MemoryOptions{}) // one broker, two instances
	h1 := NewHub(Options{PubSub: ps})
	h2 := NewHub(Options{PubSub: ps})
	defer h1.Close()
	defer h2.Close()
	s1, s2 := serve(t, h1), serve(t, h2)

	alice := dial(t, s1, "alice", nil)
	bob := dial(t, s2, "bob", nil)
	waitConns(t, h1, 1)
	waitConns(t, h2, 1)
	time.Sleep(100 * time.Millisecond) // let both pub/sub subscriptions settle

	_ = bob.WriteMessage(websocket.TextMessage, []byte("join:room-1"))
	if got := read(t, bob); got != "joined" {
		t.Fatalf("bob got %q", got)
	}

	// Published on instance 1, delivered to bob on instance 2.
	if err := h1.Broadcast(context.Background(), "room-1", []byte("hello room")); err != nil {
		t.Fatal(err)
	}
	if got := read(t, bob); got != "hello room" {
		t.Fatalf("bob got %q", got)
	}

	if err := h2.SendToUser(context.Background(), "alice", []byte("hi alice")); err != nil {
		t.Fatal(err)
	}
	if got := read(t, alice); got != "hi alice" {
		t.Fatalf("alice got %q", got)
	}

	// Account suspension disconnects alice wherever she is connected.
	if err := ps.Publish(context.Background(), "account:events", []byte(`{"action":"ACCOUNT_SUSPENDED","user_id":"alice"}`)); err != nil {
		t.Fatal(err)
	}
	_ = alice.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := alice.ReadMessage(); err == nil {
		t.Fatal("alice should have been disconnected")
	}
	waitConns(t, h1, 0)
}

func TestConnectionsPerUserAreCapped(t *testing.T) {
	h := NewHub(Options{MaxConnsPerUser: 2})
	defer h.Close()
	srv := serve(t, h)
	first := dial(t, srv, "carol", nil)
	waitConns(t, h, 1)
	time.Sleep(5 * time.Millisecond)
	dial(t, srv, "carol", nil)
	waitConns(t, h, 2)
	time.Sleep(5 * time.Millisecond)
	dial(t, srv, "carol", nil)
	waitConns(t, h, 2)
	_ = first.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := first.ReadMessage(); err == nil {
		t.Fatal("the oldest connection should have been closed")
	}
}

func TestOriginPolicy(t *testing.T) {
	h := NewHub(Options{AllowedOrigins: []string{"https://app.example.com"}})
	defer h.Close()
	srv := serve(t, h)
	u := "ws" + strings.TrimPrefix(srv.URL, "http") + "/?u=x"
	if _, _, err := websocket.DefaultDialer.Dial(u, http.Header{"Origin": {"https://evil.example"}}); err == nil {
		t.Fatal("foreign origin must be refused")
	}
	c, _, err := websocket.DefaultDialer.Dial(u, http.Header{"Origin": {"https://app.example.com"}})
	if err != nil {
		t.Fatalf("allowed origin: %v", err)
	}
	_ = c.Close()
}

func TestSubprotocolNegotiation(t *testing.T) {
	h := NewHub(Options{Subprotocols: []string{"app-auth"}})
	defer h.Close()
	srv := serve(t, h)
	u := "ws" + strings.TrimPrefix(srv.URL, "http") + "/?u=sp"
	d := websocket.Dialer{Subprotocols: []string{"app-auth", "opaque-token"}}
	c, resp, err := d.Dial(u, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if got := resp.Header.Get("Sec-WebSocket-Protocol"); got != "app-auth" {
		t.Fatalf("negotiated %q, want app-auth", got)
	}
}

// TestSubprotocolServerPreference: when a client offers several accepted
// subprotocols, the server's order (Options.Subprotocols) decides, whatever
// order the client lists them in. The hub makes the choice itself, so the
// behaviour does not depend on the WebSocket library's own rule.
func TestSubprotocolServerPreference(t *testing.T) {
	h := NewHub(Options{Subprotocols: []string{"app-auth", "legacy-auth"}})
	defer h.Close()
	srv := serve(t, h)
	u := "ws" + strings.TrimPrefix(srv.URL, "http") + "/?u=sp2"
	for _, offer := range [][]string{{"legacy-auth", "app-auth"}, {"app-auth", "legacy-auth"}, {"unknown", "legacy-auth"}} {
		want := "app-auth"
		if offer[0] == "unknown" {
			want = "legacy-auth"
		}
		d := websocket.Dialer{Subprotocols: offer}
		c, resp, err := d.Dial(u, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := resp.Header.Get("Sec-WebSocket-Protocol"); got != want {
			t.Fatalf("offered %v: negotiated %q, want %q", offer, got, want)
		}
		_ = c.Close()
	}
	// Nothing in common: the connection is accepted without a subprotocol.
	d := websocket.Dialer{Subprotocols: []string{"other"}}
	c, resp, err := d.Dial(u, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if got := resp.Header.Get("Sec-WebSocket-Protocol"); got != "" {
		t.Fatalf("no common subprotocol: negotiated %q, want none", got)
	}
}

// brokenPubSub refuses every subscription.
type brokenPubSub struct{ pubsub.PubSub }

func (brokenPubSub) Subscribe(context.Context, pubsub.Handler, ...string) (pubsub.Subscription, error) {
	return nil, errors.New("broker down")
}

func TestHubWithoutFanOutStillServesLocally(t *testing.T) {
	h, err := NewHubContext(context.Background(), Options{PubSub: brokenPubSub{pubsub.NewMemory(pubsub.MemoryOptions{})}})
	if err == nil {
		t.Fatal("expected the subscription error")
	}
	defer h.Close()
	srv := serve(t, h)
	c := dial(t, srv, "dave", nil)
	waitConns(t, h, 1)
	if err := h.SendToUser(context.Background(), "dave", []byte("local")); err != nil {
		t.Fatal(err)
	}
	if got := read(t, c); got != "local" {
		t.Fatalf("got %q", got)
	}
}
