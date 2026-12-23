package ws

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/omarmaarouf18/weft/kit/pubsub"
	"go.uber.org/goleak"
)

// TestMain fails the package when any of its tests leaves a goroutine behind.
func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// Hub.Close ends the fan-out subscription and both pumps of every connection,
// although no client hangs up.
func TestHubCloseStopsEveryGoroutine(t *testing.T) {
	var h *Hub
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = h.Serve(w, r, Identity{UserID: r.URL.Query().Get("u")}, nil)
	}))
	defer srv.Close()
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	h = NewHub(Options{PubSub: pubsub.NewMemory(pubsub.MemoryOptions{})})
	for _, user := range []string{"alice", "bob", "carol"} {
		dial(t, srv, user, nil)
	}
	waitConns(t, h, 3)
	h.Close()
	waitEmpty(t, h)
}

// A connection that arrives once the hub is closed (http.Server.Shutdown does
// not wait for upgraded connections) is not served: nothing would ever
// disconnect it.
func TestClosedHubServesNobody(t *testing.T) {
	h := NewHub(Options{})
	srv := serve(t, h)
	h.Close()
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/?u=late", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := c.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseGoingAway) {
		t.Errorf("a connection to a closed hub stays open: %v", err)
	}
	waitEmpty(t, h)
}

// Joining a room while the connection is being closed (a revoked session, a
// slow client) must not leave the dead connection in the room for good.
func TestJoinDuringCloseLeavesNoRoom(t *testing.T) {
	h := NewHub(Options{})
	defer h.Close()
	for range 5000 {
		c := &Conn{hub: h, send: make(chan []byte, 1), rooms: map[string]struct{}{}}
		var wg sync.WaitGroup
		wg.Go(func() { c.Join("room") })
		wg.Go(c.Close)
		wg.Wait()
	}
	waitEmpty(t, h)
}
